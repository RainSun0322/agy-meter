package client

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/agydb"
	"agy-meter/internal/agydb/agydbtest"
	"agy-meter/internal/api"
)

func (c *clockwork) set(name string, on bool) {
	if p := filepath.Join(c.dir, name); on {
		os.WriteFile(p, nil, 0o600)
	} else {
		os.Remove(p)
	}
}

func (c *clockwork) statusAsked() int {
	b, _ := os.ReadFile(filepath.Join(c.dir, "status"))
	return len(b)
}

// chat makes a call every ten seconds, so that a conversation is never quiet.
func (c *clockwork) chat(d time.Duration) {
	for range d / (10 * time.Second) {
		c.calls++
		c.db.Turn(c.now, "m", "M", agydbtest.Usage{ID: strconv.Itoa(c.calls), Input: 1})
		c.run(5)
	}
}

// owners returns how many calls each account has in the end. A call that is sent again
// replaces what the server knew about it.
func (r *rig) owners() map[string]int {
	last := map[string]string{}
	for _, c := range r.srv.calls() {
		last[c.ID] = c.Acct
	}
	n := map[string]int{}
	for _, acct := range last {
		n[acct]++
	}
	return n
}

func (r *rig) told() string { return r.srv.reports[len(r.srv.reports)-1].Problem }

// Google cannot be reached when the client starts, for example because a proxy is not up yet.
// Whoever goes on working never leaves a quiet minute, but agy has to be asked again.
func TestGoogleCannotBeReachedAtFirst(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	alice := c.cfg.AccountKey("alice@gmail.com")
	c.set("offline", true)
	c.db.Turn(c.now.Add(-time.Hour), "m", "M", agydbtest.Usage{ID: "before the installation", Input: 1})
	c.chat(20 * time.Second)
	if c.statusAsked() != 1 || c.told() != "" {
		t.Errorf("asked %d times, told %q", c.statusAsked(), c.told())
	}
	c.chat(20 * time.Second)
	want := `无法识别终端里登录的账号：没能向 Google 验证登录：Post "https://oauth2.googleapis.com/token": dial tcp 198.18.0.1:443: connectex: No connection could be made because the target machine actively refused it.`
	if c.statusAsked() != 2 || c.told() != want {
		t.Errorf("asked %d times, told %q", c.statusAsked(), c.told())
	}
	c.chat(30 * time.Minute)
	if n := c.statusAsked(); n < 8 || n > 10 { // after 1, 2, 4 and then every 5 minutes
		t.Errorf("asked %d times in half an hour", n)
	}
	if n := c.owners(); n[""] != c.calls+1 || len(n) != 1 {
		t.Errorf("%v", n)
	}
	for _, rep := range c.srv.reports {
		for _, u := range rep.Usage {
			if u.Acct != "" {
				t.Fatalf("the server got %q", u.Acct)
			}
		}
	}

	c.set("offline", false)
	c.chat(6 * time.Minute)
	if n := c.owners(); n[alice] != c.calls || n[""] != 1 {
		t.Errorf("%d calls after the start and one before it: %v", c.calls, n)
	}
	if c.told() != "" {
		t.Errorf("still told %q", c.told())
	}
	n := len(c.srv.calls())
	c.restart()
	c.pass(2, false)
	if len(c.srv.calls()) != n {
		t.Error("sent again after a restart")
	}
}

// The panel is told at once when a problem is over, even if nothing is used.
func TestProblemIsOver(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	c.pass(2, true)
	for range 3 {
		c.set("offline", true)
		c.now = c.now.Add(2 * time.Minute)
		c.pass(4, true)
		if c.told() == "" {
			t.Fatal("no problem")
		}
		c.set("offline", false)
		n := len(c.srv.reports)
		for ReadState().Problem != "" {
			if c.pass(1, false); len(c.srv.reports) > n+5 {
				t.Fatal("it does not end")
			}
		}
		if c.told() != "" {
			t.Errorf("the client knows, but the server was last told %q", c.told())
		}
	}
}

// A problem that only the user can solve is looked at again when agy is used again.
func TestAppIsSignedInAgain(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".gemini", "antigravity", "conversations")
	os.MkdirAll(dir, 0o755)
	WriteFile(filepath.Join(home, ".gemini", "jetski-standalone-oauth-token"), nil, 0o600)
	db := agydbtest.Create(t, filepath.Join(dir, "app.db"))
	defer db.Close()
	talk := func(id string) {
		c.now = c.now.Add(3 * time.Minute)
		db.Turn(c.now, "m", "M", agydbtest.Usage{ID: id, Input: 1})
		c.run(40)
	}
	talk("one")
	if !strings.Contains(c.told(), "应用把登录存在单独的文件里") {
		t.Fatalf("told %q", c.told())
	}
	os.WriteFile(filepath.Join(c.dir, "antigravity"), []byte("app@gmail.com"), 0o600)
	talk("two")
	if n := c.owners(); n[c.cfg.AccountKey("app@gmail.com")] != 2 || c.told() != "" {
		t.Errorf("%v, told %q", n, c.told())
	}
}

// Nothing is settled after a day: somebody else may have been signed in at first.
func TestAccountsAreNotAssumedForLong(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	c.set("offline", true)
	c.pass(3, true)
	c.now = c.now.Add(30 * time.Hour)
	c.pass(4, true)
	c.set("offline", false)
	c.pass(40, false)
	if n := c.owners(); n[c.cfg.AccountKey("alice@gmail.com")] != 4 || n[""] != 3 {
		t.Errorf("%v", n)
	}
	// A conversation that is only found now does not belong to her either.
	old := agydbtest.Create(t, filepath.Join(c.rig.dir, "old.db"))
	defer old.Close()
	old.Turn(c.now.Add(-30*time.Hour), "m", "M", agydbtest.Usage{ID: "old", Input: 1})
	c.pass(3, false)
	if n := c.owners(); n[""] != 4 {
		t.Errorf("%v", n)
	}
	// Nor to whoever comes next.
	c.set("own", false)
	c.pass(3, true)
	os.WriteFile(filepath.Join(c.dir, "own"), []byte("bob@gmail.com"), 0o600)
	c.pass(3, true)
	if n := c.owners(); n[""] != 4 || n[c.cfg.AccountKey("bob@gmail.com")] != 6 {
		t.Errorf("%v", n)
	}
}

// What the status line tells is newer than what agy was asked before.
func TestStatusLineOvertakesAQuestion(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	c.pass(1, true)
	asked := c.now
	c.now = c.now.Add(10 * time.Second)
	c.d.homes[0].asked = c.now
	c.d.setLogin(c.d.homes[0], login{ts: c.now.Unix(), key: "bob"})
	c.d.takePoll(t.Context(), c.now, pollResult{home: c.d.homes[0], at: asked, email: "alice@gmail.com", quota: true, rs: []api.Reading{{Bucket: "gemini-5h", Remaining: .5, At: asked.Unix()}}})
	if l, _ := c.d.q.lastLogin(""); l.key != "bob" {
		t.Errorf("%+v", l)
	}
	var rep api.Report
	c.d.q.batch(&rep)
	if len(rep.Quota) != 1 || rep.Quota[0].Acct != c.cfg.AccountKey("alice@gmail.com") {
		t.Errorf("%+v", rep.Quota)
	}
}

// The account may become known while a report is under way that still lacks it.
func TestAccountIsKnownWhileSending(t *testing.T) {
	r := newRig(t)
	q := r.d.q
	add := func(id string, ts int64) {
		acct, _ := q.loginAt("t3/x")
		if _, err := q.addCalls(r.d.cfg, "a.db", id, []agydb.Call{{ID: id, Time: time.Unix(ts, 0)}}, acct, func(int) string { return api.AppT3 }); err != nil {
			t.Fatal(err)
		}
	}
	add("before anybody asked", 50)
	q.setLogin("t3/x", login{ts: 100})
	q.setLogin("", login{ts: 100})
	add("meanwhile", 200)
	batch := func() (accts []string, done func() error) {
		var rep api.Report
		done, err := q.batch(&rep)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range rep.Usage {
			accts = append(accts, c.Acct)
		}
		return accts, done
	}
	accts, done := batch()
	if !slices.Equal(accts, []string{"", ""}) {
		t.Errorf("%q", accts)
	}
	q.setLogin("", login{ts: 300, key: "somebody else"})
	q.setLogin("t3/x", login{ts: 300, key: "K"})
	if err := done(); err != nil {
		t.Fatal(err)
	}
	if accts, done = batch(); !slices.Equal(accts, []string{"K"}) {
		t.Errorf("%q", accts)
	}
	done()
	if n, _ := q.pending(); n != 0 {
		t.Errorf("%d still pending", n)
	}
}

// While nobody uses agy, it does not matter that Google cannot be reached. A conversation that
// is still open does not count.
func TestIdleAndOffline(t *testing.T) {
	defer func(old bool) { lateTimes = old }(lateTimes)
	for _, lateTimes = range []bool{false, true} {
		c := newClockwork(t, api.Pace{Idle: 60 * 60})
		c.pass(3, true)
		c.pass(2, false)
		c.now = c.now.Add(8 * time.Hour)
		c.set("offline", true)
		c.pass(30, false)
		if c.told() != "" || c.statusAsked() > 10 {
			t.Errorf("%v: told %q, asked %d times", lateTimes, c.told(), c.statusAsked())
		}
		c.pass(10, true)
		if !strings.HasPrefix(c.told(), "没能确认终端里登录的账号，仍按原来的统计：没能向 Google 验证登录") {
			t.Errorf("%v: told %q", lateTimes, c.told())
		}
		c.set("offline", false)
		c.pass(6, true)
		if n := c.owners(); n[c.cfg.AccountKey("alice@gmail.com")] != c.calls || c.told() != "" {
			t.Errorf("%v: %v, told %q", lateTimes, n, c.told())
		}
	}
}

// Somebody is signed in, but agy does not know the address until it renews the sign-in.
func TestAgyDoesNotKnowTheAddress(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		c := newClockwork(t, api.Pace{NoPoll: quiet})
		c.set("nameless", true)
		c.pass(4, true)
		if !strings.Contains(c.told(), "已登录，但 agy 还不知道邮箱") {
			t.Errorf("told %q", c.told())
		}
		if want := map[bool]int{false: 1, true: 0}[quiet]; c.asked() != want {
			t.Errorf("asked for the quota %d times, want %d", c.asked(), want)
		}
		c.set("expired", true)
		if quiet {
			c.set("nameless", false) // somebody has used agy
		}
		c.d.homes[0].forget() // half an hour has passed
		c.pass(6, true)
		if n := c.owners(); n[c.cfg.AccountKey("alice@gmail.com")] != 10 || c.told() != "" {
			t.Errorf("%v, told %q", n, c.told())
		}
	}
}

// Now and then agy cannot read what is stored and takes it for a sign-out.
func TestSignedOutByMistake(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	alice := c.cfg.AccountKey("alice@gmail.com")
	c.chat(time.Minute)
	c.set("own", false)
	c.now = c.now.Add(2 * time.Minute)
	c.chat(10 * time.Second)
	if l, _ := c.d.q.lastLogin(""); l.key != "" {
		t.Fatal("not noticed, so this shows nothing")
	}
	os.WriteFile(filepath.Join(c.dir, "own"), []byte("alice@gmail.com"), 0o600)
	c.chat(time.Minute)
	if n := c.owners(); n[alice] != c.calls {
		t.Errorf("%d calls: %v", c.calls, n)
	}

	// An idle device finds out as well.
	c.pass(10, false)
	c.set("own", false)
	Kick("SessionStart", strings.NewReader(""))
	c.run(3)
	if l, _ := c.d.q.lastLogin(""); l.key != "" {
		t.Fatal("not noticed, so this shows nothing")
	}
	os.WriteFile(filepath.Join(c.dir, "own"), []byte("alice@gmail.com"), 0o600)
	c.pass(2, false)
	if l, _ := c.d.q.lastLogin(""); l.key != alice {
		t.Error("she stays signed out")
	}
}

// Windows does not always tell that a file has changed while it is open, so it is read again and
// again. That does not mean that somebody uses it.
func TestSwitchWhileAConversationIsOpen(t *testing.T) {
	defer func(old bool) { lateTimes = old }(lateTimes)
	for _, lateTimes = range []bool{false, true} {
		c := newClockwork(t, api.Pace{NoPoll: true})
		c.pass(3, true)
		os.WriteFile(filepath.Join(c.dir, "own"), []byte("bob@gmail.com"), 0o600)
		c.pass(12, false)
		c.db.Turn(c.now.Add(-30*time.Second), "m", "M", agydbtest.Usage{ID: "began a while ago", Input: 1})
		c.pass(3, true)
		if n := c.owners(); n[c.cfg.AccountKey("alice@gmail.com")] != 3 || n[c.cfg.AccountKey("bob@gmail.com")] != 4 {
			t.Errorf("%v: %v", lateTimes, n)
		}
	}
}

// What agy says when it is asked for the quota does not sign anybody out.
func TestQuotaRefused(t *testing.T) {
	c := newClockwork(t, api.Pace{})
	c.set("refused", true)
	c.pass(3, true)
	if l, _ := c.d.q.lastLogin(""); l.key != c.cfg.AccountKey("alice@gmail.com") || c.told() != "" {
		t.Errorf("%+v, told %q", l, c.told())
	}
	if n := c.asked(); n != 1 {
		t.Errorf("asked %d times in three minutes", n)
	}
}

// Whoever signs in while a conversation goes on is recognised, too.
func TestSignInWithoutAQuietMinute(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	c.set("own", false)
	c.chat(20 * time.Second)
	os.WriteFile(filepath.Join(c.dir, "own"), []byte("bob@gmail.com"), 0o600)
	c.chat(2 * time.Minute)
	if n := c.owners(); n[c.cfg.AccountKey("bob@gmail.com")] != c.calls {
		t.Errorf("%d calls: %v", c.calls, n)
	}
}

// agy is installed while the client is running. Windows changes the PATH only for programs
// that are started from then on.
func TestAgyIsInstalledLater(t *testing.T) {
	c := newClockwork(t, api.Pace{})
	c.d.q.Close()
	defer func(old func() []string) { agycli.System = old }(agycli.System)
	path := t.TempDir()
	agycli.System = func() []string { return []string{"Path=" + path, "AGY_METER_HOME=/elsewhere"} }
	c.cfg.Agy = ""
	c.start(c.cfg)
	c.pass(3, true)
	if !strings.Contains(c.told(), "没有找到 agy 程序") {
		t.Fatalf("told %q", c.told())
	}
	dir := filepath.Join(t.TempDir(), "agy")
	place(t, filepath.Join(dir, "agy"))
	c.pass(2, true)
	if c.told() == "" {
		t.Error("nobody has said yet where it is")
	}
	path += string(filepath.ListSeparator) + dir
	c.pass(2, true)
	if n := c.owners(); n[c.cfg.AccountKey("alice@gmail.com")] != 7 || c.told() != "" {
		t.Errorf("%v, told %q", n, c.told())
	}
	if c.asked() == 0 || Home() == "/elsewhere" {
		t.Errorf("asked for the quota %d times, home %s", c.asked(), Home())
	}

	// An update is noticed as well; until then the old version could not answer.
	os.Remove(filepath.Join(c.dir, "own"))
	c.pass(3, true)
	os.WriteFile(filepath.Join(c.dir, "own"), []byte("bob@gmail.com"), 0o600)
	asked := c.statusAsked()
	os.Chtimes(filepath.Join(dir, agyName()), time.Time{}, time.Now().Add(-time.Hour))
	c.pass(2, false)
	if c.statusAsked() == asked {
		t.Error("the new version was not asked")
	}
}

// An old agy may come first on the PATH, or something else with that name, such as a launcher
// which opens a window whatever it is asked.
func TestSeveralPrograms(t *testing.T) {
	c := newClockwork(t, api.Pace{})
	c.d.q.Close()
	c.cfg.Agy = ""
	launcher, old, current := t.TempDir(), t.TempDir(), t.TempDir()
	place(t, filepath.Join(launcher, "agy"))
	place(t, filepath.Join(old, "agy"))
	WriteFile(filepath.Join(c.dir, "launcher"), []byte(launcher), 0o600)
	WriteFile(filepath.Join(c.dir, "older"), []byte(old), 0o600)
	t.Setenv("PATH", strings.Join([]string{launcher, old, current}, string(filepath.ListSeparator)))
	c.start(c.cfg)
	c.pass(3, true)
	if !strings.Contains(c.told(), "1.5.24 太旧") {
		t.Errorf("told %q", c.told())
	}
	place(t, filepath.Join(current, "agy"))
	c.pass(2, true)
	if n := c.owners(); n[c.cfg.AccountKey("alice@gmail.com")] != 5 || c.told() != "" {
		t.Errorf("%v, told %q", n, c.told())
	}
	if exists(filepath.Join(c.dir, "window")) {
		t.Error("the launcher has opened a window")
	}
	var out strings.Builder
	if err := Doctor(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"agy（命令行）：不是命令行版，" + launcher, "agy（命令行）：1.5.24，" + old, "agy（命令行）：1.6.3，" + current, "起 a***e@gmail.com\n  账号：a***e@gmail.com"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

// Where agy is a script that fails, its own words say why. They do not tell whose directory it is.
func TestBrokenScript(t *testing.T) {
	c := newClockwork(t, api.Pace{})
	c.set("script", true)
	c.chat(2 * time.Minute)
	why := "agy login：exit status 1（tracer: " + filepath.Join("~", "agy") + ": Operation not permitted）"
	if got := c.told(); got != "无法识别终端里登录的账号："+why {
		t.Errorf("told %q", got)
	}
	c.cfg.Save()
	home, _ := os.UserHomeDir()
	WriteFile(file("client.log"), []byte("open "+filepath.Join(home, "x")+": denied\n"), 0o600)
	var out strings.Builder
	if err := Doctor(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"agy（命令行）：没有回答，", "账号：识别不出，" + why, "open " + filepath.Join("~", "x") + ": denied"} {
		if s := out.String(); !strings.Contains(s, want) || strings.Contains(s, home) {
			t.Errorf("no %q, or %s, in\n%s", want, home, s)
		}
	}
}

// With an API key there is no account, whether the background process knows the key or not.
func TestAPIKeyIsNoProblem(t *testing.T) {
	c := newClockwork(t, api.Pace{})
	c.set("own", false)
	WriteFile(filepath.Join(c.rig.dir, "..", "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o600)
	c.restart()
	c.pass(3, true)
	if n := c.owners(); n[api.AcctAPIKey] != 3 || c.told() != "" || c.statusAsked()+c.asked() != 0 {
		t.Errorf("%v, told %q, asked %d times", n, c.told(), c.statusAsked()+c.asked())
	}
	if s := ReadState(); len(s.Accounts) != 1 || !s.Accounts[0].APIKey || s.Accounts[0].Note != "" {
		t.Errorf("%+v", s.Accounts)
	}
}

// Every problem is told, but not whose directory it is about.
func TestProblems(t *testing.T) {
	r := newRig(t)
	home, _ := os.UserHomeDir()
	for i, dir := range []string{"antigravity-cli", "antigravity"} {
		dir = filepath.Join(home, ".gemini", dir, "conversations")
		os.MkdirAll(dir, 0o755)
		db := agydbtest.Create(t, filepath.Join(dir, "a.db"))
		db.Turn(r.now, "m", "M", agydbtest.Usage{ID: strconv.Itoa(i), Input: 1})
		db.Close()
	}
	r.now = r.now.Add(time.Minute)
	r.run(3)
	r.d.problems["x"] = "open " + filepath.Join(home, "x") + ": permission denied"
	want := "无法识别终端里登录的账号：没有找到 agy 程序\n无法识别 App、IDE 里登录的账号：没有找到 agy 程序。请在设备上运行 agy-meter agy 选择处理方式\nopen " + filepath.Join("~", "x") + ": permission denied"
	if got := r.d.problem(); got != want {
		t.Errorf("%q", got)
	}
}
