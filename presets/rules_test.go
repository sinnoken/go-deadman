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

// 總覽 internet 與區網範本 tasks 沒有單一驗證來源（tasks 的目標在使用者區網內），
// 因此不要求檔頭說明與驗證日期；其餘專題 preset 一律要有。
var headerExempt = map[string]bool{"internet": true, "tasks": true}

var verifiedLine = regexp.MustCompile(`^# 驗證：(\d{4}-\d{2}-\d{2})，`)

// presetFile 只列出允許的鍵；搭配 KnownFields 讓拼錯的鍵（例如 hots:）直接失敗，
// 否則 LoadConfig 會靜默忽略，改去解析 name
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

		// 名稱：執行檔名比對會先轉小寫，所以只允許小寫英數與連字號
		if !nameRule.MatchString(n) {
			t.Errorf("%s: name must match %s", n, nameRule)
		}

		// 不認得的鍵
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		var pf presetFile
		if err := dec.Decode(&pf); err != nil {
			t.Errorf("%s: %v", n, err)
		}

		// 檔頭：第一行是中文說明註解，接著有驗證日期註解，日期不可在未來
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
					if err != nil || d.After(time.Now()) {
						t.Errorf("%s: bad verification date %q", n, m[1])
					}
				}
			}
			if !found {
				t.Errorf("%s: missing a %q comment", n, "# 驗證：YYYY-MM-DD，…")
			}
		}

		// 重複目標：主機名稱不分大小寫、IP 正規化後比較（2001:db8::1 與 2001:0db8::1 相同）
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

		// ipv6 preset 的每個目標都要直接寫 IPv6 位址（名稱解析會優先取 IPv4）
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

func hasHan(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

// README 的 Presets 表格與總數要與內嵌的 preset 一致（名稱、說明、目標數）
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

// 群組名稱（"--- Tier-1 backbone"）的上限；畫面上當群組標題顯示，太長會被截斷
const maxSeparatorLabel = 24

// separatorLabelProblems 檢查分隔列的群組名稱：有分隔列的 preset 每一列都要有名稱
// （不可混用有名稱與純 "---"），名稱為可列印 ASCII、不超過 maxSeparatorLabel 字元、
// 同一份 preset 內不可重複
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
