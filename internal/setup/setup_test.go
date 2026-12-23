package setup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/client"
)

func sandbox(t *testing.T) (settings string, cfg *client.Config) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("AGY_METER_HOME", filepath.Join(h, "my meter")) // a space must survive sh
	settings = filepath.Join(h, ".gemini", "antigravity-cli", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o755)
	os.MkdirAll(client.Home(), 0o700) // enrolling creates it before anything is installed
	return settings, &client.Config{Server: "http://127.0.0.1", Token: "t"}
}

func line(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		StatusLine map[string]any `json:"statusLine"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%v in %s", err, b)
	}
	return v.StatusLine
}

func TestStatusLineRoundTrip(t *testing.T) {
	mark := "'"
	if runtime.GOOS == "windows" {
		mark = `"`
	}
	for name, orig := range map[string]string{
		"absent":    "",
		"others":    "{\n    \"model\": \"x\",\n\t\"permissions\": {\"allow\": [ \"command(git)\" ]},   \"trustedWorkspaces\": []\n}",
		"custom":    `{"statusLine":{"type":"command","command":"~/mine.sh","padding":1},"model":"x"}`,
		"disabled":  `{"statusLine":{"command":"~/mine.sh","enabled":false}}`,
		"malformed": `{"statusLine": true, "model": "x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			path, cfg := sandbox(t)
			if orig != "" {
				os.WriteFile(path, []byte(orig), 0o640)
			}
			if err := setStatusLine(cfg); err != nil {
				t.Fatal(err)
			}
			l := line(t, path)
			if c := command("x"); l["command"] != command("statusline") || (!strings.HasPrefix(c, mark) && len(strings.Fields(c)) != 2) {
				t.Errorf("command %v", l["command"])
			}
			if name == "custom" && (cfg.StatusLine != "~/mine.sh" || l["padding"] != 1.0 || l["stack_with_default"] != nil) {
				t.Errorf("the user's status line was not kept: %q %v", cfg.StatusLine, l)
			}
			if name != "custom" && (cfg.StatusLine != "" || l["stack_with_default"] != true) {
				t.Errorf("%q %v", cfg.StatusLine, l)
			}
			if err := setStatusLine(cfg); err != nil { // installing twice must keep the first backup
				t.Fatal(err)
			}
			if err := restoreStatusLine(); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(path)
			if orig == "" {
				if !os.IsNotExist(err) {
					t.Errorf("file was left behind: %s", b)
				}
				return
			}
			if string(b) != orig {
				t.Errorf("not restored byte for byte:\n%s\n%s", orig, b)
			}
			if st, _ := os.Stat(path); st.Mode().Perm() != 0o640 && runtime.GOOS != "windows" {
				t.Errorf("mode %v", st.Mode())
			}
		})
	}
}

// An update may write the path of the program differently, for example because Windows gave
// it another short name. The status line must not end up calling itself.
func TestStatusLineIsNeverItsOwnPredecessor(t *testing.T) {
	t.Run("recorded command", func(t *testing.T) { predecessor(t, true, "// edited by the user") })
	t.Run("untouched file", func(t *testing.T) { predecessor(t, false, "") })
}

func predecessor(t *testing.T, recorded bool, edited string) {
	const orig = `{"statusLine":{"command":"~/mine.sh"},"model":"x"}`
	old := `C:\\Users\\JANEDO~1\\AGY-ME~1\\bin\\AGY-ME~1.EXE statusline`
	path, cfg := sandbox(t)
	os.WriteFile(path, []byte(orig), 0o644)
	if err := setStatusLine(cfg); err != nil {
		t.Fatal(err)
	}
	bak, err := readBackup() // turn it into what an older version left
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	now, _ := json.Marshal(command("statusline"))
	b = []byte(strings.Replace(string(b), string(now), `"`+old+`"`, 1))
	if !strings.Contains(string(b), old) {
		t.Fatalf("the test did not set up the old line: %s", b)
	}
	bak.Written, bak.Command = hash(b), ""
	if recorded {
		json.Unmarshal([]byte(`"`+old+`"`), &bak.Command)
	}
	bak.save()
	if edited != "" { // a change to another setting must survive as well
		b = []byte(strings.Replace(string(b), `"x"`, `"y"`, 1))
	}
	os.WriteFile(path, b, 0o644)

	if err := setStatusLine(cfg); err != nil {
		t.Fatal(err)
	}
	if l := line(t, path); l["command"] != command("statusline") || cfg.StatusLine != "~/mine.sh" {
		t.Errorf("line %v, the user's own is now %q", l, cfg.StatusLine)
	}
	if err := restoreStatusLine(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); edited == "" && string(b) != orig {
		t.Errorf("not restored: %s", b)
	} else if l := line(t, path); l["command"] != "~/mine.sh" || (edited != "" && !strings.Contains(string(b), `"y"`)) {
		t.Errorf("not restored, or the later edit is lost: %s", b)
	}

	// The program's folder was deleted by hand, so that nothing remembers the original.
	setStatusLine(cfg)
	os.RemoveAll(client.Home())
	fresh := &client.Config{Server: "http://127.0.0.1", Token: "t"}
	if err := setStatusLine(fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.StatusLine != "" {
		t.Errorf("the status line would call itself: %q", fresh.StatusLine)
	}
	if err := restoreStatusLine(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "statusLine") || !strings.Contains(string(b), `"model": "`) {
		t.Errorf("after uninstalling: %s", b)
	}
}

func TestStatusLineKeepsLaterEdits(t *testing.T) {
	path, cfg := sandbox(t)
	os.WriteFile(path, []byte(`{"model":"x","statusLine":{"command":"mine"}}`), 0o644)
	if err := setStatusLine(cfg); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.Replace(string(b), `"x"`, `"y"`, 1)), 0o644) // agy saved another setting
	if err := restoreStatusLine(); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	if l := line(t, path); l["command"] != "mine" || !strings.Contains(string(b), `"y"`) {
		t.Errorf("%s", b)
	}
	// Once the user has replaced our line, it is not ours to touch.
	setStatusLine(cfg)
	os.WriteFile(path, []byte(`{"statusLine":{"command":"theirs"}}`), 0o644)
	if err := restoreStatusLine(); err != nil || line(t, path)["command"] != "theirs" {
		t.Error(err)
	}
}

func TestBrokenSettingsAreLeftAlone(t *testing.T) {
	path, cfg := sandbox(t)
	os.WriteFile(path, []byte("{ // comment\n}"), 0o644)
	if err := setStatusLine(cfg); err == nil {
		t.Error("accepted invalid JSON")
	}
	if b, _ := os.ReadFile(path); string(b) != "{ // comment\n}" {
		t.Errorf("%s", b)
	}
}

func TestPluginFiles(t *testing.T) {
	sandbox(t)
	if err := writePlugin(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"plugin.json", "hooks.json", "sidecars/agent/sidecar.json"} {
		b, err := os.ReadFile(filepath.Join(pluginDir(), f))
		if err != nil || !json.Valid(b) {
			t.Errorf("%s: %v %s", f, err, b)
		}
	}
}

// The user's own status line, and the clean-up after an uninstall on Windows, are command
// lines with quoted paths.
func TestCommandLinesKeepTheirQuotes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Test User")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script, body := "my line.sh", "#!/bin/sh\nprintf '%s|' \"$@\"\n"
	if runtime.GOOS == "windows" {
		script, body = "my line.cmd", "@echo %~1^|%~2^|\r\n"
	}
	path := filepath.Join(dir, script)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := Shell(context.Background(), `"`+path+`" "a  b" c`).CombinedOutput()
	if got := strings.TrimSpace(string(out)); err != nil || got != "a  b|c|" {
		t.Errorf("got %q, %v", got, err)
	}

	mark := filepath.Join(dir, "left behind.txt")
	if err := launch(Shell(context.Background(), `echo ok > "`+mark+`"`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the launched command ran", func() bool { _, err := os.Stat(mark); return err == nil })
	if err := removeHome(dir); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the directory is gone", func() bool { _, err := os.Stat(dir); return os.IsNotExist(err) })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("not true after 10 s: %s", what)
}
