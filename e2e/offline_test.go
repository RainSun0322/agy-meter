//go:build e2e

package e2e

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestOffline follows a computer that must not report. Its usage comes in a file at first. When the
// client is allowed one day, it reports the same calls, and nothing counts twice.
func TestOffline(t *testing.T) {
	agy := findAgy(t)
	base, admin := startServer(t)
	m := &model{}
	api := httptest.NewServer(m)
	defer api.Close()
	home, work := filepath.Join(t.TempDir(), "home"), t.TempDir()
	write := func(path, text string, mode os.FileMode) {
		p := filepath.Join(home, path)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	quota, err := os.ReadFile("../internal/agycli/testdata/usage_family.json")
	if err != nil {
		t.Fatal(err)
	}
	ends := time.Now().Add(3 * 24 * time.Hour).UTC().Format(time.RFC3339)
	write("quota.json", regexp.MustCompile(`2026-12-\d\dT\d\d:\d\d:\d\dZ`).ReplaceAllString(string(quota), ends), 0o644)
	write(".gemini/antigravity/settings.json", `{"modelProvider":"gemini"}`, 0o600)
	write(".gemini/bin/agy", `#!/bin/sh
[ "$1" = --version ] && { echo 1.6.3; exit; }
[ "$1" = --log-file ] && shift 2
[ "$1" = --app_data_dir=antigravity ] || { echo "Error: not signed in; run 'agy login' to sign in" >&2; exit 1; }
shift
case "$*" in
  "login --status") echo "Signed in as office.user@gmail.com (Google OAuth)." ;;
  "usage --json") cat "$HOME/quota.json" ;;
  *) exit 2 ;;
esac
`, 0o755)
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "AGY_METER_UNIT_DIR=" + home + "/no-systemd"}
	sh := func(script string) string {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Env, c.Dir = env, work
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return string(out)
	}
	ask := func(prompt string) {
		t.Helper()
		c := exec.Command(agy, "--app_data_dir=antigravity", "-p", prompt, "--output-format", "json")
		c.Dir = home
		c.Env = append(env, "GEMINI_API_KEY=not-a-real-key", "GOOGLE_GEMINI_BASE_URL="+api.URL, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
		if out, err := c.Output(); err != nil || !strings.Contains(string(out), `"SUCCESS"`) {
			t.Fatal(err, string(out))
		}
	}
	matches := func(what string) {
		t.Helper()
		var u struct {
			Total struct {
				Calls, Input, Output int64
				CacheRead            int64 `json:"cache_read"`
			}
			Rows []struct{ Name string }
		}
		post(t, admin, "GET", base+"/api/usage?by=user", "", &u)
		if x := u.Total; x.Calls != m.calls || x.Input != m.input || x.CacheRead != m.cached || x.Output != m.output || len(u.Rows) != 1 || u.Rows[0].Name != "guest" {
			t.Fatalf("%s: server has %+v, the model charged %d %d %d %d", what, u, m.calls, m.input, m.cached, m.output)
		}
	}

	ask("one")
	ask("two")
	sh("curl -fsSo offline " + base + "/dl/agy-meter-offline-linux-amd64 && chmod +x offline")
	out := sh("echo | ./offline") // the running week began four days ago, so all of this is yet to come
	t.Log("\n" + out)
	if !strings.Contains(out, "没有可以导出的") || !strings.Contains(out, "o***r@gmail.com") {
		t.Error("the week before")
	}
	out = sh("echo | ./offline --days 1 --name office --out usage.jsonl")
	t.Log("\n" + out)
	file, err := os.ReadFile(filepath.Join(work, "usage.jsonl"))
	if err != nil || strings.Contains(string(file), "office.user") || strings.Contains(string(file), home) || !strings.Contains(string(file), "o***r@gmail.com") {
		t.Fatalf("%v\n%s", err, file)
	}
	if _, err := os.Stat(filepath.Join(home, ".agy-meter")); err == nil {
		t.Error("something was left behind")
	}

	var user struct{ ID int64 }
	post(t, admin, "POST", base+"/api/admin/users", `{"username":"guest"}`, &user)
	post(t, admin, "POST", fmt.Sprintf("%s/api/admin/imports?owner=%d", base, user.ID), string(file), nil)
	matches("from the file")
	var pools poolView
	post(t, admin, "GET", base+"/api/pools", "", &pools)
	if len(pools.Pools) != 1 || len(pools.Pools[0].Gauges) != 4 {
		t.Errorf("%+v", pools)
	}

	var code struct{ Unix string }
	post(t, admin, "POST", fmt.Sprintf("%s/api/admin/users/%d/deploy", base, user.ID), "", &code)
	t.Cleanup(func() { sh("[ ! -e ~/.agy-meter/bin/agy-meter ] || ~/.agy-meter/bin/agy-meter uninstall") })
	if out := sh(code.Unix + " --name office"); !strings.Contains(out, "首次上报成功") {
		t.Fatal(out)
	}
	matches("reported as well")
	post(t, admin, "DELETE", base+"/api/admin/imports/1", "", nil)
	matches("without the file")
	var accounts []struct{ Email string }
	post(t, admin, "GET", base+"/api/accounts", "", &accounts)
	if len(accounts) != 1 {
		t.Errorf("one account, whichever way it comes: %+v", accounts)
	}
}
