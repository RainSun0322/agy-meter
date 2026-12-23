//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// acp talks to `agy acp` the way T3 Code does.
type acp struct {
	t   *testing.T
	in  io.Writer
	out *bufio.Reader
	id  int
}

func (a *acp) call(method string, params, result any) {
	a.t.Helper()
	a.id++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": a.id, "method": method, "params": params})
	if _, err := a.in.Write(append(b, '\n')); err != nil {
		a.t.Fatal(err)
	}
	for {
		line, err := a.out.ReadBytes('\n')
		if err != nil {
			a.t.Fatal(method, err)
		}
		var m struct {
			ID     int
			Method string
			Result json.RawMessage
			Error  json.RawMessage
		}
		if json.Unmarshal(line, &m) != nil || m.Method != "" || m.ID != a.id {
			continue // a notification
		}
		if m.Error != nil {
			a.t.Fatalf("%s: %s", method, m.Error)
		}
		if result != nil {
			json.Unmarshal(m.Result, result)
		}
		return
	}
}

// TestT3Code covers agy inside T3 Code: it has its own data directory, and somebody else
// may be signed in there than in the terminal.
func TestT3Code(t *testing.T) {
	agy := findAgy(t)
	base, admin := startServer(t)
	api := httptest.NewServer(&model{})
	defer api.Close()

	home := filepath.Join(t.TempDir(), "home")
	profile := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", strings.Repeat("5e", 32))
	release := strings.Repeat("c4", 32)
	arch := map[string]string{"amd64": "x64"}[runtime.GOARCH]
	if arch == "" {
		arch = runtime.GOARCH
	}
	managed := filepath.Join(home, ".t3", "tools", "antigravity-acp", runtime.GOOS+"-"+arch)
	write := func(path, text string, mode os.FileMode) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	quota, err := os.ReadFile("../internal/agycli/testdata/usage_family.json")
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(home, "quota.json"), string(quota), 0o644)
	os.MkdirAll(profile, 0o755)
	// The agy that T3 Code installed has to be asked about T3 Code's directory, and only that.
	write(filepath.Join(managed, "active.json"), `{"releaseId":"`+release+`"}`, 0o600)
	write(filepath.Join(managed, "versions", release, "antigravity"), fmt.Sprintf(`#!/bin/sh
[ "$1" = --log-file ] && shift 2
[ "$1 $2" = "--gemini_dir=%s --app_data_dir=antigravity-acp" ] || { echo "wrong directory: $*" >&2; exit 2; }
shift 2
[ -n "$SSH_CONNECTION" ] || { echo "would read the keyring of the terminal's agy" >&2; exit 2; }
case "$*" in
  "login --status") echo "Signed in as bob.li@gmail.com (Google OAuth)." ;;
  "usage --json") cat "$HOME/quota.json" ;;
  *) exit 2 ;;
esac
`, profile), 0o755)
	// In the terminal somebody else is signed in.
	write(filepath.Join(home, ".local", "bin", "agy"), standIn, 0o755)
	write(filepath.Join(home, "email"), "alice.chen@gmail.com", 0o644)

	env := []string{"HOME=" + home, "PATH=" + home + "/.local/bin:/usr/bin:/bin", "AGY_METER_UNIT_DIR=" + home + "/no-systemd"}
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
	var code struct{ Unix string }
	post(t, admin, "POST", base+"/api/admin/deploy", "", &code)
	sh(code.Unix)
	t.Cleanup(func() { sh("[ ! -e ~/.agy-meter/bin/agy-meter ] || ~/.agy-meter/bin/agy-meter uninstall") })

	c := exec.Command(agy, "acp", "--gemini-dir", profile, "--app-data-dir", "antigravity-acp")
	c.Dir = t.TempDir()
	c.Env = append(env, "GEMINI_HOME="+profile, "AGY_ACP_FORCE_FILE_STORAGE=1", "AGY_CLI_DISABLE_AUTO_UPDATE=true", "BROWSER=/bin/true",
		"GEMINI_API_KEY=not-a-real-key", "GOOGLE_GEMINI_BASE_URL="+api.URL)
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer c.Wait()
	defer in.Close()
	a := &acp{t: t, in: in, out: bufio.NewReader(out)}
	a.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, nil)
	a.call("authenticate", map[string]any{"methodId": "gemini-api-key"}, nil)
	var session struct{ SessionID string }
	a.call("session/new", map[string]any{"cwd": c.Dir, "mcpServers": []any{}}, &session)
	ask := func(text string) {
		t.Helper()
		var r struct{ StopReason string }
		a.call("session/prompt", map[string]any{"sessionId": session.SessionID, "prompt": []any{map[string]any{"type": "text", "text": text}}}, &r)
		if r.StopReason != "end_turn" {
			t.Fatal(r.StopReason)
		}
	}
	ask("first")
	ask("second") // the session stays open, as it does in T3 Code

	var u struct {
		Rows []struct {
			Name  string
			Calls int64
			Input int64
		}
	}
	var pools poolView
	for end := time.Now().Add(80 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		post(t, admin, "GET", base+"/api/usage?by=account", "", &u)
		post(t, admin, "GET", base+"/api/pools", "", &pools)
		if len(u.Rows) == 1 && u.Rows[0].Name == "b***i@gmail.com" && u.Rows[0].Calls == 2 && len(pools.Pools) == 2 && len(pools.Pools[0].Gauges) == 4 && len(pools.Pools[1].Gauges) == 4 {
			break
		}
		if time.Now().After(end) {
			log, _ := os.ReadFile(filepath.Join(home, ".agy-meter", "client.log"))
			t.Fatalf("usage %+v\npools %+v\n%s", u, pools, log)
		}
	}
	t.Logf("two calls and four gauges of the account signed in to T3 Code: %+v", u.Rows)
	if s := sh("~/.agy-meter/bin/agy-meter status"); !strings.Contains(s, "终端：a***n@gmail.com") || !strings.Contains(s, "T3 Code：b***i@gmail.com") {
		t.Error(s)
	}
	if got := programs(t, admin, base); len(got) != 1 || got["T3 Code"] != 2 {
		t.Error("calls by program:", got)
	}
	ask("third")
	for end := time.Now().Add(40 * time.Second); u.Rows[0].Calls != 3; time.Sleep(300 * time.Millisecond) {
		post(t, admin, "GET", base+"/api/usage?by=account", "", &u)
		if time.Now().After(end) {
			t.Fatalf("%+v", u)
		}
	}
	t.Log("a later answer in the same session arrived too")
}
