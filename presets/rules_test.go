package presets

import (
	"bytes"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// The overview internet and LAN template tasks have no single verification source (tasks targets sit on the user's LAN),
// so they need no header description or verification date; all other themed presets do.
var headerExempt = map[string]bool{"internet": true, "tasks": true}

var verifiedLine = regexp.MustCompile(`^# 驗證：(\d{4}-\d{2}-\d{2})，`)

// presetFile lists only allowed keys; with KnownFields a misspelled key (e.g. hots:) fails instead of
// LoadConfig silently ignoring it and resolving name.
type presetFile struct {
	Description string  `yaml:"description"`
	Interval    string  `yaml:"interval"`
	Jitter      float64 `yaml:"jitter"`
	Palette     string  `yaml:"palette"`
	Size        int     `yaml:"size"`
	DF          bool    `yaml:"df"`
	Devices     []struct {
		Name string `yaml:"name"`
		IP   string `yaml:"ip"`
		Host string `yaml:"host"`
	} `yaml:"devices"`
}

func TestPresetFilesFollowRules(t *testing.T) {
	nameRule := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	for _, n := range Names() {
		data, _ := Get(n)

		// name: exe-name matching lowercases first, so only lowercase alphanumerics and hyphens are allowed
		if !nameRule.MatchString(n) {
			t.Errorf("%s: name must match %s", n, nameRule)
		}

		// unknown keys
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		var pf presetFile
		if err := dec.Decode(&pf); err != nil {
			t.Errorf("%s: %v", n, err)
		}

		// header: line 1 is the Chinese description comment, then the verification date comment; the date must not be in the future
		if !headerExempt[n] {
			lines := strings.Split(string(data), "\n")
			if len(lines) < 2 || !strings.HasPrefix(lines[0], "# ") || !hasHan(lines[0]) {
				t.Errorf("%s: first line must be a Chinese description comment", n)
			}
			found := false
			for _, l := range lines {
				if m := verifiedLine.FindStringSubmatch(l); m != nil {
					found = true
					d, err := time.Parse(time.DateOnly, m[1])
					// dates are written in the maintainer's time zone, at most 14 hours ahead of UTC
					if err != nil || d.After(time.Now().Add(14*time.Hour)) {
						t.Errorf("%s: bad verification date %q", n, m[1])
					}
				}
			}
			if !found {
				t.Errorf("%s: missing a %q comment", n, "# 驗證：YYYY-MM-DD，…")
			}
		}

		// duplicate targets: hosts compare case-insensitively, IPs after normalization (2001:db8::1 equals 2001:0db8::1)
		seen := map[string]bool{}
		for _, d := range pf.Devices {
			key := strings.ToLower(strings.TrimSpace(d.Host))
			if d.IP != "" {
				if a, err := netip.ParseAddr(d.IP); err == nil {
					key = "ip:" + a.String()
				}
			}
			if key == "" {
				key = "name:" + strings.ToLower(strings.TrimSpace(d.Name))
			}
			if strings.HasPrefix(key, "name:---") {
				continue
			}
			if seen[key] {
				t.Errorf("%s: duplicate target %s", n, key)
			}
			seen[key] = true
		}

		// ipv6 preset: every target must be a literal IPv6 address (name resolution prefers IPv4)
		if n == "ipv6" {
			for _, d := range pf.Devices {
				if strings.HasPrefix(strings.TrimSpace(d.Name), "---") {
					continue
				}
				if a, err := netip.ParseAddr(d.IP); err != nil || !a.Is6() || a.Is4In6() {
					t.Errorf("ipv6: target %q must have an IPv6 literal in ip, got %q", d.Name, d.IP)
				}
			}
		}
	}
}

// One target has one name in every preset; otherwise the same address reads as two different things (#60).
func TestTargetsHaveOneName(t *testing.T) {
	type use struct{ preset, name string }
	first := map[string]use{}
	for _, n := range Names() {
		data, _ := Get(n)
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		for _, d := range cfg.Devices {
			key := d.IP + strings.ToLower(d.Host) // LoadConfig allows only one of them
			if d.IsSeparator() || key == "" {
				continue
			}
			u, ok := first[key]
			if !ok {
				first[key] = use{n, d.Name}
			} else if u.name != d.Name {
				t.Errorf("%s: %s is named %q, but %q in %s", n, key, d.Name, u.name, u.preset)
			}
		}
	}
}

// ipLine matches an ip: entry and its trailing comment. It reads the raw file because the decoder drops comments.
var ipLine = regexp.MustCompile(`(?m)^ +ip: "([^"]+)"(?: +# (.+))?$`)

// ipReference is what .github/scripts/check_presets.py compares an address with: the operator's name for it,
// or its origin AS when it has none.
var ipReference = regexp.MustCompile(`^(AS[1-9][0-9]*|[a-z0-9-]+(\.[a-z0-9-]+)+)$`)

// Every public address names its reference, so a wrong or moved one can be found without ping (#60).
// LAN addresses in the tasks template have nothing to compare with.
func TestPublicAddressesHaveReference(t *testing.T) {
	refs := map[string]string{}
	for _, n := range Names() {
		data, _ := Get(n)
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		want := 0
		for _, d := range cfg.Devices {
			if d.IP != "" {
				want++
			}
		}
		lines := ipLine.FindAllStringSubmatch(string(data), -1)
		if len(lines) != want {
			t.Errorf("%s: %d ip: lines match the expected layout, want %d", n, len(lines), want)
		}
		for _, m := range lines {
			ip, ref := m[1], m[2]
			if a, err := netip.ParseAddr(ip); err != nil || a.IsPrivate() {
				continue
			}
			if !ipReference.MatchString(ref) {
				t.Errorf("%s: %s needs its official name or AS number as a comment, got %q", n, ip, ref)
			}
			if prev, ok := refs[ip]; ok && prev != ref {
				t.Errorf("%s: %s has reference %q, but %q elsewhere", n, ip, ref, prev)
			}
			refs[ip] = ref
		}
	}
}

func hasHan(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

// The README Presets table and total must match the embedded presets (name, description, target count).
func TestReadmePresetTable(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile("(?m)^\\| `([a-z0-9-]+)` \\| (.+?) \\| (\\d+) \\|$")
	rows := map[string][2]string{}
	for _, m := range row.FindAllStringSubmatch(string(readme), -1) {
		rows[m[1]] = [2]string{m[2], m[3]}
	}

	names := Names()
	if total := regexp.MustCompile(`\*\*(\d+) embedded presets\*\*`).FindStringSubmatch(string(readme)); total == nil || total[1] != strconv.Itoa(len(names)) {
		t.Errorf("README preset count = %v, want %d", total, len(names))
	}
	for _, n := range names {
		data, _ := Get(n)
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		targets := 0
		for _, d := range cfg.Devices {
			if !d.IsSeparator() {
				targets++
			}
		}
		r, ok := rows[n]
		switch {
		case !ok:
			t.Errorf("README Presets table is missing %s", n)
		case r[0] != cfg.Description:
			t.Errorf("%s: README description %q, YAML %q", n, r[0], cfg.Description)
		case r[1] != strconv.Itoa(targets):
			t.Errorf("%s: README says %s targets, YAML has %d", n, r[1], targets)
		}
		delete(rows, n)
	}
	for n := range rows {
		t.Errorf("README Presets table lists %s, which is not embedded", n)
	}
}

func TestUnknownKeyIsRejected(t *testing.T) {
	dec := yaml.NewDecoder(strings.NewReader("devices:\n  - name: a\n    hots: example.com\n"))
	dec.KnownFields(true)
	var pf presetFile
	if err := dec.Decode(&pf); err == nil || !strings.Contains(err.Error(), "hots") {
		t.Fatalf("a misspelled key should fail, got %v", err)
	}
}

// Maximum group name length ("--- Tier-1 backbone"); shown as a group heading in the UI, so long names are truncated.
const maxSeparatorLabel = 24

// separatorLabelProblems checks separator group names: in a preset with separators every row needs a name
// (no mixing named and bare "---"), printable ASCII, at most maxSeparatorLabel characters,
// and unique within the preset.
func separatorLabelProblems(devices []*monitor.Device) []string {
	var problems []string
	seps, labelled := 0, 0
	seen := map[string]bool{}
	for _, d := range devices {
		if !d.IsSeparator() {
			continue
		}
		seps++
		label := d.SeparatorLabel()
		if label == "" {
			continue
		}
		labelled++
		if len(label) > maxSeparatorLabel {
			problems = append(problems, "label "+strconv.Quote(label)+" is longer than "+strconv.Itoa(maxSeparatorLabel))
		}
		for _, r := range label {
			if r < 0x20 || r > 0x7e {
				problems = append(problems, "label "+strconv.Quote(label)+" must be printable ASCII")
				break
			}
		}
		key := strings.ToLower(label)
		if seen[key] {
			problems = append(problems, "duplicate label "+strconv.Quote(label))
		}
		seen[key] = true
	}
	if labelled != 0 && labelled != seps {
		problems = append(problems, strconv.Itoa(seps-labelled)+" of "+strconv.Itoa(seps)+" separators have no label")
	}
	return problems
}

func TestPresetSeparatorLabels(t *testing.T) {
	for _, n := range Names() {
		data, _ := Get(n)
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		for _, p := range separatorLabelProblems(cfg.Devices) {
			t.Errorf("%s: %s", n, p)
		}
	}
}

func TestSeparatorLabelRules(t *testing.T) {
	cases := map[string]struct {
		yaml string
		ok   bool
	}{
		"no separators":   {"devices: [{ip: 192.0.2.1}]", true},
		"plain only":      {"devices: [{ip: 192.0.2.1}, {name: '---'}, {ip: 192.0.2.2}]", true},
		"all labelled":    {"devices: [{name: '--- A'}, {ip: 192.0.2.1}, {name: '--- B'}, {ip: 192.0.2.2}]", true},
		"mixed":           {"devices: [{name: '--- A'}, {ip: 192.0.2.1}, {name: '---'}, {ip: 192.0.2.2}]", false},
		"too long":        {"devices: [{name: '--- " + strings.Repeat("x", maxSeparatorLabel+1) + "'}, {ip: 192.0.2.1}]", false},
		"max length":      {"devices: [{name: '--- " + strings.Repeat("x", maxSeparatorLabel) + "'}, {ip: 192.0.2.1}]", true},
		"duplicate":       {"devices: [{name: '--- A'}, {ip: 192.0.2.1}, {name: '--- a'}, {ip: 192.0.2.2}]", false},
		"non-ASCII":       {"devices: [{name: '--- 台灣'}, {ip: 192.0.2.1}]", false},
		"control char":    {"devices: [{name: \"--- A\\tB\"}, {ip: 192.0.2.1}]", false},
		"dashes in label": {"devices: [{name: '--- Tier-1 backbone'}, {ip: 192.0.2.1}]", true},
	}
	for name, c := range cases {
		cfg, err := monitor.LoadConfig([]byte(c.yaml))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if p := separatorLabelProblems(cfg.Devices); (len(p) == 0) != c.ok {
			t.Errorf("%s: problems = %q, want ok=%v", name, p, c.ok)
		}
	}
}
