//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// standIn answers like an agy that is signed in, which a test cannot be. The formats are
// those of the real program; the numbers are a real family plan's.
const standIn = `#!/bin/sh
[ "$1" = --log-file ] && shift 2
case "$*" in
  --version) echo 1.6.3 ;;
  "login --status") echo "Signed in as $(cat "$HOME/email") (Google OAuth)." ;;
  "usage --json") cat "$HOME/quota.json" ;;
  *) exit 2 ;;
esac
`

type gauge struct {
	Bucket    string
	Remaining float64
	Capacity  float64 `json:"capacity_usd"`
	Other     float64 `json:"other_usd"`
	Members   []struct {
		Name       string
		USD, Share float64
	}
}

type poolView struct {
	Counted, Pending int
	Totals           []struct {
		Bucket      string
		Have, Units float64
	}
	Pools []struct {
		ID     int64
		Name   string
		SameAs int64 `json:"same_as"`
		Gauges []gauge
	}
}

// TestFamily follows what the whole system is for: two accounts of one family, signed in on
// two machines, use up one quota. The real agy writes the conversations.
func TestFamily(t *testing.T) {
	agy := findAgy(t)
	base, admin := startServer(t)
	api := httptest.NewServer(&model{})
	defer api.Close()

	// The reset times of the recorded reading are moved, so that all windows are running.
	recorded, err := os.ReadFile("../internal/agycli/testdata/usage_family.json")
	if err != nil {
		t.Fatal(err)
	}
	reading := func(offset time.Duration) string {
		left := []time.Duration{81 * time.Hour, 4 * time.Hour, 114 * time.Hour, 2 * time.Hour}
		i := 0
		return regexp.MustCompile(`"reset_time":"[^"]*"`).ReplaceAllStringFunc(string(recorded), func(string) string {
			at := time.Now().Add(left[i] + offset).UTC().Truncate(time.Second)
			i++
			return `"reset_time":"` + at.Format(time.RFC3339) + `"`
		})
	}
	family := reading(0)

	// talk lets the real agy hold a conversation and returns its database.
	talk := func(prompts int) string {
		t.Helper()
		home := t.TempDir()
		os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755)
		os.WriteFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o600)
		for i := range prompts {
			args := []string{"-p", fmt.Sprint("question ", i), "--output-format", "json"}
			if i > 0 {
				args = append(args, "--continue")
			}
			c := exec.Command(agy, args...)
			c.Dir = home
			c.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "GEMINI_API_KEY=not-a-real-key", "GOOGLE_GEMINI_BASE_URL=" + api.URL, "AGY_CLI_DISABLE_AUTO_UPDATE=true"}
			if out, err := c.Output(); err != nil || !strings.Contains(string(out), `"SUCCESS"`) {
				t.Fatal(err, string(out))
			}
		}
		dbs, _ := filepath.Glob(filepath.Join(home, ".gemini", "antigravity-cli", "conversations", "*.db"))
		if len(dbs) != 1 {
			t.Fatal(dbs)
		}
		return dbs[0]
	}

	var code struct{ Unix string }
	post(t, admin, "POST", base+"/api/admin/deploy", "", &code)
	type machine struct {
		home string
		sh   func(string) string
		put  func(db string)
	}
	setUp := func(name, email, quota string) machine {
		t.Helper()
		home := filepath.Join(t.TempDir(), name)
		os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755)
		os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli", "conversations"), 0o755)
		os.WriteFile(filepath.Join(home, ".local", "bin", "agy"), []byte(standIn), 0o755)
		os.WriteFile(filepath.Join(home, "email"), []byte(email), 0o644)
		os.WriteFile(filepath.Join(home, "quota.json"), []byte(quota), 0o644)
		m := machine{home: home}
		m.sh = func(script string) string {
			t.Helper()
			c := exec.Command("sh", "-c", script)
			c.Env = []string{"HOME=" + home, "PATH=" + home + "/.local/bin:/usr/bin:/bin", "AGY_METER_UNIT_DIR=" + home + "/no-systemd"}
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", script, err, out)
			}
			return string(out)
		}
		m.put = func(db string) {
			t.Helper()
			b, err := os.ReadFile(db)
			if err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(home, ".gemini", "antigravity-cli", "conversations", filepath.Base(db))
			os.WriteFile(dst+".tmp", b, 0o600)
			os.Rename(dst+".tmp", dst)
		}
		m.sh(code.Unix + " --name " + name)
		t.Cleanup(func() { m.sh("[ ! -e ~/.agy-meter/bin/agy-meter ] || ~/.agy-meter/bin/agy-meter uninstall") })
		return m
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(60 * time.Second); !ok(); time.Sleep(500 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("did not happen: ", what)
			}
		}
		t.Log(what)
	}
	pools := func() (v poolView) { post(t, admin, "GET", base+"/api/pools", "", &v); return }
	byAccount := func() map[string][2]float64 {
		var u struct {
			Rows []struct {
				Name       string
				Calls, USD float64
			}
		}
		post(t, admin, "GET", base+"/api/usage?by=account", "", &u)
		out := map[string][2]float64{}
		for _, r := range u.Rows {
			out[r.Name] = [2]float64{r.Calls, r.USD}
		}
		return out
	}

	/* ---- both machines read the same quota: it is recognised as one ---- */
	laptop := setUp("laptop", "alice.chen@gmail.com", family)
	desktop := setUp("desktop", "bob.li@gmail.com", family)
	const alice, bob = "a***n@gmail.com", "b***i@gmail.com"
	eventually("two accounts with the same quota are waiting for confirmation", func() bool {
		v := pools()
		return len(v.Pools) == 2 && v.Pending == 1 && (v.Pools[0].SameAs != 0 || v.Pools[1].SameAs != 0) && len(v.Pools[0].Gauges) == 4
	})

	/* ---- each machine's usage goes to its account ---- */
	laptop.put(talk(2))
	desktop.put(talk(1))
	eventually("usage is counted per account", func() bool {
		u := byAccount()
		return u[alice][0] == 2 && u[bob][0] == 1
	})

	/* ---- merged, with a plan and a baseline, everybody's share shows ---- */
	v := pools()
	post(t, admin, "PUT", fmt.Sprintf("%s/api/admin/pools/%d", base, v.Pools[1].ID), fmt.Sprintf(`{"into":%d}`, v.Pools[0].ID), nil)
	post(t, admin, "PUT", fmt.Sprintf("%s/api/admin/pools/%d", base, v.Pools[0].ID), `{"plan":"pro"}`, nil)
	post(t, admin, "PUT", base+"/api/admin/settings", `{"pro_base":{"gemini-weekly":2}}`, nil)
	v = pools()
	if len(v.Pools) != 1 || v.Pending != 0 || v.Counted != 1 {
		t.Fatalf("%+v", v)
	}
	usd := byAccount()
	for _, g := range v.Pools[0].Gauges {
		if g.Bucket != "gemini-weekly" {
			continue
		}
		if len(g.Members) != 2 || g.Capacity != 2 || math.Abs(g.Remaining-0.5897426009178162) > 1e-9 {
			t.Fatalf("%+v", g)
		}
		known := 0.0
		for _, m := range g.Members {
			known += m.USD
			if want := usd[m.Name][1]; want <= 0 || math.Abs(m.USD-want) > 1e-9 || math.Abs(m.Share-want/2) > 1e-9 {
				t.Errorf("%s: %+v, but the statistics say $%g", m.Name, m, want)
			}
			t.Logf("%s used $%.4f, %.2f%% of the weekly quota", m.Name, m.USD, 100*m.Share)
		}
		if math.Abs(g.Other-(2*(1-g.Remaining)-known)) > 1e-9 {
			t.Errorf("used elsewhere: %+v", g)
		}
		t.Logf("used elsewhere: $%.4f, left: %.1f%%", g.Other, 100*g.Remaining)
	}
	for _, x := range v.Totals {
		if x.Bucket == "gemini-weekly" && (x.Units != 1 || math.Abs(x.Have-0.5897426009178162) > 1e-9) {
			t.Errorf("the family counts more than once: %+v", x)
		}
	}

	/* ---- somebody else signs in on the laptop ---- */
	other := reading(-20 * time.Hour)
	os.WriteFile(filepath.Join(laptop.home, "email"), []byte("carol@gmail.com"), 0o644)
	os.WriteFile(filepath.Join(laptop.home, "quota.json"), []byte(other), 0o644)
	var usage struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID        string  `json:"id"`
						Remaining float64 `json:"remaining_fraction"`
						Reset     string  `json:"reset_time"`
					}
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(other), &usage); err != nil {
		t.Fatal(err)
	}
	quota := map[string]any{}
	for _, g := range usage.Command.Data.Groups {
		for _, b := range g.Buckets {
			quota[b.ID] = map[string]any{"remaining_fraction": b.Remaining, "reset_time": b.Reset}
		}
	}
	payload, _ := json.Marshal(map[string]any{"email": "carol@gmail.com", "plan_tier": "Google AI Pro", "version": "1.6.3", "cwd": "/secret/project", "quota": quota})
	os.WriteFile(filepath.Join(laptop.home, "payload"), payload, 0o644)
	laptop.sh("~/.agy-meter/bin/agy-meter statusline < ~/payload") // what the screen of agy does
	time.Sleep(3 * time.Second)
	laptop.put(talk(1))
	eventually("usage after the switch belongs to the new account", func() bool {
		u := byAccount()
		return u["c***l@gmail.com"][0] == 1 && u[alice][0] == 2 && u[bob][0] == 1
	})
	if v = pools(); len(v.Pools) != 2 || v.Pending != 0 {
		t.Errorf("an account with its own quota was taken for a family member: %+v", v)
	}

	/* ---- nothing private left the machines ---- */
	res, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	for _, m := range []machine{laptop, desktop} {
		out := m.sh("~/.agy-meter/bin/agy-meter scan --json")
		for _, private := range []string{"alice.chen", "bob.li", "carol@", "/secret", "question", m.home, ".gemini"} {
			if strings.Contains(out, private) {
				t.Errorf("%q would be reported:\n%.600s", private, out)
			}
		}
	}
}
