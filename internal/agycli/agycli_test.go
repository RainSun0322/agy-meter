package agycli

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 23, 12, 17, 0, 0, time.UTC)

func TestParseUsageFamilyPlan(t *testing.T) {
	b, err := os.ReadFile("testdata/usage_family.json") // captured from a real family account
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ParseUsage(b, now)
	if err != nil || len(rs) != 4 {
		t.Fatal(rs, err)
	}
	got := map[string]float64{}
	for _, r := range rs {
		got[r.Bucket] = r.Remaining
		if r.ResetAt == 0 || r.At != now.Unix() {
			t.Errorf("%+v", r)
		}
	}
	if got["gemini-weekly"] != 0.5897426009178162 || got["3p-5h"] != 0.9228017330169678 {
		t.Error(got)
	}
	if rs[0].Window != "weekly" || rs[1].Window != "5h" || rs[2].Models != "Claude Opus 5.5, Claude Sonnet 5.5" {
		t.Errorf("%+v", rs)
	}
}

func TestFullGaugeHasNoReset(t *testing.T) {
	rs, err := ParseUsage([]byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"G","buckets":[
		{"id":"gemini-weekly","window":"weekly","remaining_fraction":1,"reset_time":"2026-12-30T11:49:44Z"},
		{"id":"off","remaining_fraction":0.5,"disabled":true},{"id":"unknown"}]}]}}}`), now)
	if err != nil || len(rs) != 1 || rs[0].ResetAt != 0 {
		t.Fatal(rs, err)
	}
	for _, bad := range []string{``, `Error: Please sign in`, `{"status":"ERROR","error":"x"}`, `{"status":"SUCCESS"}`} {
		if _, err := ParseUsage([]byte(bad), now); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestParseAccount(t *testing.T) {
	for out, want := range map[string]string{
		"Signed in as a.b+c@example.com (Google OAuth).\n": "a.b+c@example.com",
		"Signed in as x@corp.example.org.\r\n":             "x@corp.example.org",
		"Signed in as y@example.com\n":                     "y@example.com",
	} {
		if got, err := parseAccount(out); got != want || err != nil {
			t.Errorf("%q -> %q, %v", out, got, err)
		}
	}
	// Everything else that 1.6.4 can say when it exits with 0.
	for out, want := range map[string]error{
		"Signed in (Google OAuth).\r\n":                                     ErrNoAddress,
		"Signed in.\n":                                                      ErrNoAddress,
		"Signed in as a service account\n":                                  ErrNoAddress,
		"Signed in via Gemini API key (GEMINI_API_KEY).\n":                  ErrAPIKey,
		"Signed in via Enterprise LLM Gateway (https://llm.example.com).\n": SignedOut{"（使用 Enterprise LLM Gateway）"},
	} {
		if got, err := parseAccount(out); got != "" || !errors.Is(err, want) {
			t.Errorf("%q -> %q, %v, want %v", out, got, err, want)
		}
	}
	if _, err := parseAccount("Welcome back, me@example.com!\nbye\n"); err == nil || err.Error() != "agy login：无法识别的输出（Welcome back, *** bye）" {
		t.Error(err)
	}
}

func TestFailures(t *testing.T) {
	const refused = `Post "https://oauth2.googleapis.com/token": dial tcp 198.18.0.1:443: connectex: No connection could be made because the target machine actively refused it.`
	status := errors.New("exit status 1")
	for errout, want := range map[string]string{
		"W1225 04:29:03.7 1 x.go:987] Error: no\nError: could not verify saved credentials: " + refused + "\n": "没能向 Google 验证登录：" + refused,
		"Error: first line\r\nsecond line about me@example.com\r\n":                                            "agy login：first line second line about ***",
		"error: usage is not available\n":                                                                      "agy login：usage is not available",
		"flag provided but not defined: -x\nUsage:\n":                                                          "agy login：flag provided but not defined: -x Usage:",
		"": "agy login：exit status 1",
		"\r\ntracer: Operation not permitted, ask me@example.com\r\nsecond line\r\n": "agy login：exit status 1（tracer: Operation not permitted, ask ***）",
		"Error: modelProvider is set to \"gemini\" in settings.json, but ...\n":      ErrAPIKey.Error(),
		"Error: " + strings.Repeat("很", 2000):                                        "agy login：" + strings.Repeat("很", 993) + "…",
	} {
		if err := (CLI{}).failed(t.Context(), "login", errout, status); err.Error() != want {
			t.Errorf("%.80q -> %q", errout, err)
		}
	}
	for _, errout := range []string{"Error: something\n", "waiting\n"} {
		if err := (CLI{}).failed(t.Context(), "login", errout, errSlow); err.Error() != "agy login："+errSlow.Error() {
			t.Error(err)
		}
	}
}

// A program that never answers is told apart from one that fails.
func TestSlow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	p := filepath.Join(t.TempDir(), "agy")
	os.WriteFile(p, []byte("#!/bin/sh\nexec sleep 20\n"), 0o755)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := (CLI{Path: p}).Account(ctx); !errors.Is(err, errSlow) {
		t.Error(err)
	}
}

func TestChanges(t *testing.T) {
	sep := string(filepath.ListSeparator)
	path := func(dirs ...string) string { return strings.Join(dirs, sep) }
	was := []string{"Path=" + path("/windows", "/gone"), "HTTPS_PROXY=old", "LANG=zh", "REMOVED=x", "MINE=system", "AGY_METER_HOME=/a", "=C:=C:\\dir"}
	is := []string{"Path=" + path("/windows", "/agy/bin/"), "https_proxy=new", "LANG=zh", "ADDED=y", "MINE=system", "AGY_METER_HOME=/b"}
	own := []string{"PATH=" + path("/WINDOWS/", "/gone", "", "/only/here", "/agy/bin"), "HTTPS_PROXY=old", "LANG=en", "REMOVED=x", "MINE=set by hand", "TEMP=/t", "AGY_METER_HOME=/a"}
	set, gone := changes(own, was, is)
	want := map[string]string{"PATH": path("/windows", "/agy/bin/", "/only/here"), "HTTPS_PROXY": "new", "ADDED": "y"}
	if !maps.Equal(set, want) || !slices.Equal(gone, []string{"REMOVED"}) {
		t.Errorf("set %q, remove %q", set, gone)
	}
	// Right after the start only what the terminal did not have yet is new.
	set, gone = changes([]string{"PATH=/windows", "LANG=en"}, is, is)
	if want = map[string]string{"PATH": path("/windows", "/agy/bin/"), "HTTPS_PROXY": "new", "ADDED": "y", "MINE": "system"}; !maps.Equal(set, want) || gone != nil {
		t.Errorf("set %q, remove %q", set, gone)
	}
	if set, gone = changes(is, is, is); len(set)+len(gone) != 0 {
		t.Errorf("set %q, remove %q", set, gone)
	}
}

// What the user changes in the settings of the system reaches the process.
func TestRefreshEnv(t *testing.T) {
	defer func(old func() []string) { System, before = old, nil }(System)
	t.Setenv("PATH", "/old")
	t.Setenv("AGY_TEST_PROXY", "")
	os.Unsetenv("AGY_TEST_PROXY")
	now := []string{"PATH=/windows"}
	System, before = func() []string { return now }, nil
	step := func(path, proxy string) {
		t.Helper()
		RefreshEnv()
		if p, x := os.Getenv("PATH"), os.Getenv("AGY_TEST_PROXY"); p != path || x != proxy {
			t.Errorf("%q, %q", p, x)
		}
	}
	sep := string(filepath.ListSeparator)
	step("/windows"+sep+"/old", "")
	now = []string{"PATH=/windows" + sep + "/agy", "AGY_TEST_PROXY=a"}
	step("/windows"+sep+"/agy"+sep+"/old", "a")
	now = []string{"PATH=/windows", "AGY_TEST_PROXY=b"}
	step("/windows"+sep+"/old", "b")
	now = nil // nobody can tell at the moment
	step("/windows"+sep+"/old", "b")
	now = []string{"PATH=/windows"}
	step("/windows"+sep+"/old", "")
}

func TestParseStatus(t *testing.T) {
	s, err := ParseStatus([]byte(`{"email":"a@example.com","plan_tier":"Antigravity Starter Quota","version":"1.6.3","cwd":"/secret",
		"quota":{"gemini-weekly":{"remaining_fraction":0.41,"reset_time":"2026-12-28T07:50:32Z","reset_in_seconds":5}}}`), now)
	if err != nil || s.Email != "a@example.com" || len(s.Quota) != 1 || s.Quota[0].Remaining != 0.41 || s.Quota[0].ResetAt == 0 {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err := ParseStatus([]byte(`{"agent_state":"authenticating"}`), now); err != nil || s.Email != "" || s.Quota != nil {
		t.Fatalf("%+v %v", s, err)
	}
}

// Where agy is looked for, and in which order.
func TestAll(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs shell scripts")
	}
	home := t.TempDir()
	put := func(dir, script string, mode os.FileMode) string {
		p := filepath.Join(home, dir, "agy")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), mode)
		return p
	}
	launcher := put("ide", `printf '1.11.2\nabc\nx64\n'`, 0o755)
	broken := put("notes", "", 0o644)
	odd := put("odd", "echo 1.6.4", 0o755)
	usual := put(".local/bin", "echo 1.6.4", 0o755)
	os.Symlink(filepath.Dir(usual), filepath.Join(home, "link"))
	path := func(dirs ...string) string {
		for i, d := range dirs {
			dirs[i] = filepath.Join(home, d)
		}
		return strings.Join(append(dirs, "relative", ""), string(filepath.ListSeparator))
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", path("ide", "notes", "odd", "link"))
	if got, want := All(broken), []string{launcher, odd, filepath.Join(home, "link", "agy")}; !slices.Equal(got[:min(3, len(got))], want) {
		t.Errorf("%q, want %q", got, want)
	}
	if got := All(usual); got[0] != usual || slices.Contains(got, filepath.Join(home, "link", "agy")) {
		t.Errorf("%q", got)
	}
	if got := Installed(t.Context(), ""); got != odd {
		t.Error(got)
	}
	if got := OnlyOnPath(t.Context()); got != odd {
		t.Error(got)
	}
	t.Setenv("PATH", path("ide"))
	if a, b := Installed(t.Context(), ""), OnlyOnPath(t.Context()); a != usual || b != "" {
		t.Error(a, b)
	}
}
