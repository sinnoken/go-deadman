#!/usr/bin/env python3
"""Check that preset entries are still right and still answer (#60). It never edits a preset.

Addresses, domains and names need only DNS and HTTPS:

- ip:   the comment on the same line is the reference. It is the operator's name for the address
        (`# dns.google`), which must still match by forward or reverse lookup, or the origin AS
        (`# AS4760`) when the address has no name.
- host: must resolve, and its site must not redirect to another domain unless the comment on the
        same line expects it (`# redirects to www.jsdelivr.com`).

GitHub runners cannot ping, so --ping-all and --ping-since measure through Globalping, from networks
around the world: nobody knows who runs the tool, so one network says little.

None of this shows that a service is about to shut down or that a company was renamed, so a review also
needs a search for announcements. Networks that filter DNS give false findings; the workflow does not
have that problem.
"""

import argparse
import glob
import ipaddress
import json
import os
import re
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from typing import NamedTuple

NAME = re.compile(r'^\s*- name: "([^"]*)"')
TARGET = re.compile(r'^\s+(ip|host): "([^"]+)"(?:\s+#\s*(.*\S))?\s*$')
# Second-level zones of country codes, where names are registered one level deeper (example.com.tw).
SECOND_LEVEL = {"ac", "co", "com", "edu", "go", "gov", "idv", "ne", "net", "or", "org"}
OK, UPDATE, UNKNOWN = "ok", "update", "unknown"
DEFAULT = "internet"  # presets.Default

GLOBALPING = "https://api.globalping.io/v1/"
HOURLY_TESTS = 250  # free quota without an account; one network asked is one test
# Regional presets are for people in that region. Every other target must answer from anywhere.
REGIONS = {
    "taiwan": {"country": "TW"},
    "taiwan-infra": {"country": "TW"},
    "china": {"country": "CN"},
    "asia-pacific": {"continent": "AS"},
}


class Target(NamedTuple):
    file: str
    line: int
    name: str
    kind: str
    value: str
    ref: str


def read_targets():
    """Read every host and public address; LAN addresses (the tasks template) have nothing to check."""
    targets, name = [], ""
    for path in sorted(glob.glob("presets/*.yaml")):
        with open(path, encoding="utf-8") as f:
            for number, line in enumerate(f, 1):
                if m := NAME.match(line):
                    name = m[1]
                elif m := TARGET.match(line):
                    if m[1] == "host" or ipaddress.ip_address(m[2]).is_global:
                        targets.append(Target(path, number, name, m[1], m[2], m[3] or ""))
    return targets


def dig(name, rtype):
    """Return the answers of type rtype, or None when no resolver gave a definite reply."""
    for server in ([], ["@1.1.1.1"], ["@8.8.8.8"]):
        out = subprocess.run(
            ["dig", *server, "+time=3", "+tries=1", "+noall", "+comments", "+answer", "-q", name, "-t", rtype],
            capture_output=True, text=True, check=False).stdout
        if re.search(r"status: (NOERROR|NXDOMAIN)", out):
            rows = [line.split(None, 4) for line in out.splitlines() if line and not line.startswith(";")]
            return [r[4].strip('"').rstrip(".").lower() for r in rows if len(r) == 5 and r[3] == rtype]
    return None


def check_origin(address, ref):
    zone = "origin.asn.cymru.com" if address.version == 4 else "origin6.asn.cymru.com"
    answers = dig(address.reverse_pointer.rsplit(".", 2)[0] + "." + zone, "TXT")
    if answers is None:
        return UNKNOWN, "origin AS lookup failed"
    if not answers:
        return UPDATE, "has no public route any more"
    origins = {"AS" + asn for answer in answers for asn in answer.split("|")[0].split()}
    if ref not in origins:
        return UPDATE, f"is announced by {', '.join(sorted(origins))}, not {ref}"
    return OK, ""


def check_ip(target):
    address = ipaddress.ip_address(target.value)
    if not target.ref:
        return UPDATE, "has no official name or AS number as a comment"
    if re.fullmatch(r"AS\d+", target.ref):
        return check_origin(address, target.ref)
    forward = dig(target.ref, "A" if address.version == 4 else "AAAA")
    if forward and address in map(ipaddress.ip_address, forward):
        return OK, ""
    # The address owner controls reverse DNS, so a matching reverse name is as good as a forward one.
    reverse = dig(address.reverse_pointer, "PTR")
    if reverse and target.ref in reverse:
        return OK, ""
    if forward is None or reverse is None:
        return UNKNOWN, f"lookup of {target.ref} failed"
    return UPDATE, (f"{target.ref} now points to {', '.join(forward) or 'nothing'}, "
                    f"and the address is called {', '.join(reverse) or 'nothing'}")


def final_host(host):
    """Follow https://host/ and return the host it ends at, or "" when there is no usable site."""
    request = urllib.request.Request(f"https://{host}/", headers={"User-Agent": "Mozilla/5.0"})
    try:
        with urllib.request.urlopen(request, timeout=8) as response:
            url = response.geturl()
    except urllib.error.HTTPError as e:
        url = e.geturl()
    except Exception:  # NTP servers, TLS errors and timeouts say nothing about the domain
        return ""
    return urllib.parse.urlsplit(url).hostname or ""


def registered(host):
    """Approximate the registered domain; enough to tell zoom.us from zoom.com."""
    labels = host.lower().split(".")
    deeper = len(labels) > 2 and len(labels[-1]) == 2 and labels[-2] in SECOND_LEVEL
    return ".".join(labels[-3 if deeper else -2:])


def check_host(target):
    answers = dig(target.value, "A")
    if answers is None:
        return UNKNOWN, "lookup failed"
    if not answers:
        return UPDATE, "does not resolve to an IPv4 address"
    final = final_host(target.value)
    if final and registered(final) != registered(target.value) and target.ref != f"redirects to {final}":
        return UPDATE, f"its site redirects to {final}"
    return OK, ""


def preset(target):
    return os.path.basename(target.file).removesuffix(".yaml")


def globalping(path, body=None):
    request = urllib.request.Request(GLOBALPING + path, data=json.dumps(body).encode() if body else None,
                                     headers={"Content-Type": "application/json", "User-Agent": "preset-check"})
    with urllib.request.urlopen(request, timeout=20) as response:
        return json.load(response)


def ping(value, where, networks):
    """Ping value from some networks and return (answered, asked); (0, 0) when nothing was measured."""
    try:
        measurement = globalping("measurements", {"type": "ping", "target": value, "locations": [where],
                                                  "limit": networks, "measurementOptions": {"packets": 3}})
        for _ in range(20):
            time.sleep(1.5)
            result = globalping("measurements/" + measurement["id"])
            if result["status"] != "in-progress":
                stats = [r["result"].get("stats") or {} for r in result["results"]]
                return sum((s.get("rcv") or 0) > 0 for s in stats), len(stats)
    except (OSError, KeyError, ValueError):  # Globalping trouble says nothing about the target
        pass
    return 0, 0


def origin(use):
    """Ask from the region when only regional presets have the target, otherwise from the whole world."""
    if all(preset(t) in REGIONS for t in use):
        return REGIONS[preset(use[0])]
    return {"magic": "world"}


def ping_each(pool, uses, networks):
    """Ping every target from some networks, in batches that fit the hourly quota, waiting when it is used up."""
    size, results = HOURLY_TESTS // networks, []
    for i in range(0, len(uses), size):
        batch = uses[i:i + size]
        quota = globalping("limits")["rateLimit"]["measurements"]["create"]
        if quota["remaining"] < len(batch) * networks:
            time.sleep(quota["reset"] + 5)
        results += pool.map(lambda u: ping(u[0].value, origin(u), networks), batch)
    return results


def check_answers(pool, uses, networks):
    """Return a finding for every target that most networks cannot reach.

    One silent network proves nothing, so targets without an answer are asked again from three more."""
    asked = ping_each(pool, uses, networks)
    silent = [i for i, (answered, _) in enumerate(asked) if answered == 0]
    for i, (answered, total) in zip(silent, ping_each(pool, [uses[i] for i in silent], 3)):
        asked[i] = answered, asked[i][1] + total
    findings = []
    for u, (answered, total) in zip(uses, asked):
        if total == 0:
            findings.append((UNKNOWN, "ping could not be measured", u))
        elif answered * 2 < total:
            findings.append((UPDATE, f"answers {answered} of {total} networks", u))
    return findings


def added_since(uses, revision):
    """Return the targets that no preset had at revision."""
    old = subprocess.run(["git", "grep", "-hoE", r'^ +(ip|host): "[^"]+"', revision, "--", "presets/*.yaml"],
                         capture_output=True, text=True, check=True).stdout
    return [u for u in uses if f'{u[0].kind}: "{u[0].value}"' not in old]


def table(findings):
    rows = ["| Presets | Name | Target | Finding |", "|---|---|---|---|"]
    return rows + [f"| {', '.join(preset(t) for t in u)} | {u[0].name} | {u[0].value} | {message} |"
                   for _, message, u in findings] + [""]


def main():
    parser = argparse.ArgumentParser(description="Check that preset entries are still right and still answer.")
    parser.add_argument("--ping-all", action="store_true", help="ping every target; can wait an hour for the quota")
    parser.add_argument("--ping-since", metavar="REVISION", help="ping only targets added since a git revision")
    parser.add_argument("--output", metavar="FILE", help="also write the report to a file")
    args = parser.parse_args()

    grouped = {}
    for target in read_targets():
        grouped.setdefault((target.kind, target.value), []).append(target)
    uses = list(grouped.values())
    with ThreadPoolExecutor(32) as pool:
        results = pool.map(lambda u: (check_ip if u[0].kind == "ip" else check_host)(u[0]), uses)
        found = [(status, message, u) for (status, message), u in zip(results, uses) if status != OK]
        pinged = uses if args.ping_all else added_since(uses, args.ping_since) if args.ping_since else []
        try:
            found += check_answers(pool, pinged, 1 if args.ping_all else 4) if pinged else []
        except OSError as e:
            found += [(UNKNOWN, f"Globalping is not available ({e})", u) for u in pinged[:1]]
    wrong = [f for f in found if f[0] == UPDATE]
    unknown = [f for f in found if f[0] == UNKNOWN]
    default = [u for u in uses if any(preset(t) == DEFAULT for t in u)]
    broken = {id(u) for _, _, u in wrong}  # a target can have two findings
    gaps = broken & {id(u) for u in default}

    report = ["## Preset check", "",
              f"{time.strftime('%Y-%m-%d', time.gmtime())}: {len(uses)} targets checked, {len(pinged)} of them pinged. "
              f"{len(broken)} to fix or replace.", ""]
    if wrong:
        report += table(wrong)
    if gaps:
        report += [f"**To fill in:** {len(gaps)} of the {len(default)} targets of the default preset. "
                   "Its size is fixed; take replacements from the themed presets, which are checked too.", ""]
    if unknown:
        report += ["Could not be checked this time:", ""] + table(unknown[:20])
    report += ["Not covered: services about to shut down and companies that were renamed. "
               "Search for announcements in every review.", "",
               "<details><summary>Compare each name with its official name</summary>", "",
               "| Name | Address | Official name or AS |", "|---|---|---|"]
    report += [f"| {u[0].name} | {u[0].value} | {u[0].ref} |" for u in uses if u[0].kind == "ip"]
    report += ["", "</details>", ""]

    text = "\n".join(report)
    print(text)
    if args.output:
        with open(args.output, "w", encoding="utf-8") as f:
            f.write(text)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as f:
            f.write(text)
        for _, message, u in wrong:
            print(f"::warning file={u[0].file},line={u[0].line}::{u[0].name} ({u[0].value}): {message}")
    if output := os.environ.get("GITHUB_OUTPUT"):
        with open(output, "a", encoding="utf-8") as f:
            f.write(f"findings={len(broken)}\n")


if __name__ == "__main__":
    main()
