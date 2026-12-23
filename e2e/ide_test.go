//go:build e2e

package e2e

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestIDE covers somebody who only uses the IDE: there is no agy on the PATH, just the one
// that the IDE keeps in ~/.gemini/bin and starts with a data directory of its own.
func TestIDE(t *testing.T) {
	agy := findAgy(t)
	base, admin := startServer(t)
	api := httptest.NewServer(&model{})
	defer api.Close()
	home := filepath.Join(t.TempDir(), "home")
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
	write("quota.json", string(quota), 0o644)
	write(".gemini/antigravity/settings.json", `{"modelProvider":"gemini"}`, 0o600)
	write(".gemini/bin/agy", `#!/bin/sh
[ "$1" = --version ] && { echo 1.6.3; exit; }
[ "$1" = --log-file ] && shift 2
[ "$1" = --app_data_dir=antigravity ] || { echo "Error: not signed in; run 'agy login' to sign in" >&2; exit 1; }
shift
case "$*" in
  "login --status") echo "Signed in as ide.user@gmail.com (Google OAuth)." ;;
  "usage --json") cat "$HOME/quota.json" ;;
  *) exit 2 ;;
esac
`, 0o755)
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "AGY_METER_UNIT_DIR=" + home + "/no-systemd"}
	sh := func(script string) string {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Env = env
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
	ask("before the installation")
	if n, _ := filepath.Glob(filepath.Join(home, ".gemini", "antigravity", "conversations", "*.db")); len(n) != 1 {
		t.Fatal("agy did not write to the directory of the IDE")
	}
	var code struct{ Unix string }
	post(t, admin, "POST", base+"/api/admin/deploy", "", &code)
	sh(code.Unix)
	t.Cleanup(func() { sh("[ ! -e ~/.agy-meter/bin/agy-meter ] || ~/.agy-meter/bin/agy-meter uninstall") })
	ask("one")
	ask("two")

	rows := map[string]int64{}
	var pools poolView
	for end := time.Now().Add(60 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		var u struct {
			Rows []struct {
				Name  string
				Calls int64
			}
		}
		post(t, admin, "GET", base+"/api/usage?by=account", "", &u)
		post(t, admin, "GET", base+"/api/pools", "", &pools)
		clear(rows)
		for _, r := range u.Rows {
			rows[r.Name] = r.Calls
		}
		if rows["i***r@gmail.com"] == 2 && rows["未知账号"] == 1 && len(pools.Pools) == 1 && len(pools.Pools[0].Gauges) == 4 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%v %+v", rows, pools)
		}
	}
	t.Log("the account and quota of the IDE were recognised without a CLI:", rows)
	if got := programs(t, admin, base); len(got) != 1 || got["App / IDE"] != 3 {
		t.Error("calls by program:", got)
	}
	if s := sh("~/.agy-meter/bin/agy-meter status"); !strings.Contains(s, "App、IDE：i***r@gmail.com") || strings.Contains(s, "终端") {
		t.Error(s)
	}
	out := sh("~/.agy-meter/bin/agy-meter doctor")
	if !strings.Contains(out, "agy（命令行）：没有") || !strings.Contains(out, "agy（IDE 自带）：1.6.3，~/.gemini/bin/agy") || !strings.Contains(out, "额度：4 个窗口") || strings.Contains(out, home) || strings.Contains(out, "ide.user") {
		t.Error(out)
	}
	t.Log("\n" + out)
}
