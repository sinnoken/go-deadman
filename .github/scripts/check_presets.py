#!/usr/bin/env python3
"""Check that preset entries are still right: addresses, domains and names (#60).

Uses only DNS and HTTPS, because GitHub runners block ICMP. It never edits a preset.

- ip:   the comment on the same line is the reference. It is the operator's name for the address
        (`# dns.google`), which must still match by forward or reverse lookup, or the origin AS
        (`# AS4760`) when the address has no name.
- host: must resolve, and its site must not redirect to another domain unless the comment on the
        same line expects it (`# redirects to www.jsdelivr.com`).

DNS cannot show that a service shut down or that a company was renamed, so a review also needs a
search for announcements. Networks that filter DNS give false findings; the workflow does not have
that problem.
"""

import glob
import ipaddress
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


def main():
    start = time.monotonic()
    uses = {}
    for target in read_targets():
        uses.setdefault((target.kind, target.value), []).append(target)
    with ThreadPoolExecutor(32) as pool:
        results = list(pool.map(lambda u: (check_ip if u[0].kind == "ip" else check_host)(u[0]), uses.values()))
    found = [(status, message, u) for (status, message), u in zip(results, uses.values()) if status != OK]
    counts = [sum(status == s for status, _, _ in found) for s in (UPDATE, UNKNOWN)]

    report = ["## Preset check", "",
              f"{len(uses)} targets checked in {time.monotonic() - start:.0f} s: "
              f"{counts[0]} need attention, {counts[1]} could not be checked.", ""]
    if found:
        report += ["| Presets | Name | Target | Finding |", "|---|---|---|---|"]
        for status, message, u in found:
            presets = ", ".join(os.path.basename(t.file).removesuffix(".yaml") for t in u)
            report.append(f"| {presets} | {u[0].name} | {u[0].value} | {message}{' (try again)' if status == UNKNOWN else ''} |")
        report.append("")
    report += ["Not covered: services that shut down and companies that were renamed. "
               "Search for announcements in every review.", "",
               "<details><summary>Compare each name with its official name</summary>", "",
               "| Name | Address | Official name or AS |", "|---|---|---|"]
    report += [f"| {u[0].name} | {u[0].value} | {u[0].ref} |" for u in uses.values() if u[0].kind == "ip"]
    report += ["", "</details>", ""]

    print("\n".join(report))
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as f:
            f.write("\n".join(report))
        for _, message, u in found:
            print(f"::warning file={u[0].file},line={u[0].line}::{u[0].name} ({u[0].value}): {message}")


if __name__ == "__main__":
    main()
