//go:build e2e

package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMove follows a device from a trial to regular operation: first its server gets
// another address, then the device is set up with another server altogether.
func TestMove(t *testing.T) {
	agy := findAgy(t)
	one, boss := startServer(t)
	two, other := startServer(t)
	m := &model{}
	api := httptest.NewServer(m)
	defer api.Close()

	home := filepath.Join(t.TempDir(), "home")
	settings := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o755)
	os.WriteFile(settings, []byte(`{"modelProvider":"gemini"}`), 0o600)
	sh := func(script string) string {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Dir = home
		c.Env = []string{"HOME=" + home, "PATH=" + filepath.Dir(agy) + ":/usr/bin:/bin", "LANG=C.UTF-8", "AGY_CLI_DISABLE_AUTO_UPDATE=true",
			"GEMINI_API_KEY=not-a-real-key", "GOOGLE_GEMINI_BASE_URL=" + api.URL, "AGY_METER_UNIT_DIR=" + home + "/no-systemd"}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() { sh("[ ! -e ~/.agy-meter/bin/agy-meter ] || ~/.agy-meter/bin/agy-meter uninstall") })
	install := func(c *http.Client, base string) string {
		t.Helper()
		var code struct{ Unix string }
		post(t, c, "POST", base+"/api/admin/deploy", "", &code)
		if !strings.Contains(code.Unix, base+"/install.sh") {
			t.Fatal(code.Unix)
		}
		out := sh(code.Unix + " --name desk")
		if !strings.Contains(out, "已注册为「desk」") || !strings.Contains(out, "首次上报成功") {
			t.Fatal(out)
		}
		return out
	}
	expect := func(c *http.Client, base string, calls int64) {
		t.Helper()
		var u struct {
			Total struct{ Calls int64 }
			Rows  []struct{ Name string }
		}
		for end := time.Now().Add(40 * time.Second); ; time.Sleep(300 * time.Millisecond) {
			post(t, c, "GET", base+"/api/usage?by=device", "", &u)
			if u.Total.Calls == calls && len(u.Rows) == 1 && u.Rows[0].Name == "desk" {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("want %d calls of one device, got %+v", calls, u)
			}
		}
	}

	sh(`agy -p one </dev/null`)
	install(boss, one)
	expect(boss, one, 1)

	target, _ := url.Parse(one)
	moved := httptest.NewServer(httputil.NewSingleHostReverseProxy(target)) // leaves the Host header alone
	defer moved.Close()
	jar := boss.Jar
	u, _ := url.Parse(moved.URL)
	jar.SetCookies(u, jar.Cookies(target))
	install(boss, moved.URL)
	sh(`agy -p two </dev/null`)
	expect(boss, moved.URL, 2)
	t.Log("the device goes on under its name after the server got another address")

	install(other, two)
	expect(other, two, 2)
	sh(`agy -p three </dev/null`)
	expect(other, two, 3)
	expect(boss, one, 2)
	t.Log("another server receives the whole history")
}
