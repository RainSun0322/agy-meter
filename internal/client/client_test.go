package client

import (
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/agydb"
	"agy-meter/internal/agydb/agydbtest"
	"agy-meter/internal/api"
	"agy-meter/internal/offline"
)

func TestMaskEmail(t *testing.T) {
	for in, want := range map[string]string{
		"Alex.Chen@gmail.com": "a***n@gmail.com", "ab@gmail.com": "a***@gmail.com", "a@gmail.com": "a***@gmail.com",
		"alex@example.com": "a***x@e***.com", "alex@mail.corp.example.co.uk": "a***x@m***.uk", "李雷雷@例子.中国": "李***雷@例***.中国",
		"": "***", "nobody": "***", "@x.com": "***", "x@": "***",
	} {
		if got := MaskEmail(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	a, b := &Config{Salt: []byte("one")}, &Config{Salt: []byte("two")}
	if a.AccountKey("X@gmail.com ") != a.AccountKey("x@gmail.com") || a.AccountKey("x@gmail.com") == b.AccountKey("x@gmail.com") {
		t.Error("account key must ignore case and depend on the salt")
	}
}

// What comes in a file must not count again when the device reports it one day.
func TestOfflineIDs(t *testing.T) {
	c := &Config{Salt: []byte("salt")}
	if got := hex.EncodeToString(offline.CallID(c.Salt, "response")); got != c.callID("response") {
		t.Errorf("%s, but reports have %s", got, c.callID("response"))
	}
}

func TestCheckServer(t *testing.T) {
	ctx := context.Background()
	for in, ok := range map[string]bool{"http://127.0.0.1:8787/": true, "http://192.168.1.4": true, "http://100.100.1.1:80": true,
		"https://meter.example.com": true, "http://8.8.8.8": false, "ftp://x": false, "meter.example.com": false, "": false} {
		got, err := CheckServer(ctx, in, false)
		if (err == nil) != ok || strings.HasSuffix(got, "/") {
			t.Errorf("%q -> %q, %v", in, got, err)
		}
	}
	if got, err := CheckServer(ctx, "http://8.8.8.8:8787/", true); err != nil || got != "http://8.8.8.8:8787" {
		t.Errorf("allowed for a trial: %q, %v", got, err)
	}
	if _, err := CheckServer(ctx, "ftp://8.8.8.8", true); err == nil {
		t.Error("only http is allowed, nothing else")
	}
}

// fake is a server that can be switched off and records what it accepted.
type fake struct {
	sync.Mutex
	down    bool
	reports []api.Report
	raw     strings.Builder
	left    bool
	pace    api.Pace
	quotaAt map[string]int64
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	if f.down || r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, `{"error":"down"}`, http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/v1/leave" {
		f.left = true
		io.WriteString(w, `{"ok":true}`)
		return
	}
	z, _ := gzip.NewReader(r.Body)
	b, _ := io.ReadAll(z)
	f.raw.Write(b)
	var rep api.Report
	json.Unmarshal(b, &rep)
	f.reports = append(f.reports, rep)
	for _, q := range rep.Quota {
		if f.quotaAt == nil {
			f.quotaAt = map[string]int64{}
		}
		f.quotaAt[q.Acct] = max(f.quotaAt[q.Acct], q.At)
	}
	json.NewEncoder(w).Encode(api.Reply{ServerTime: 1, QuotaAt: f.quotaAt, Pace: f.pace})
}

func (f *fake) calls() (out []api.Call) {
	f.Lock()
	defer f.Unlock()
	for _, r := range f.reports {
		out = append(out, r.Usage...)
	}
	return
}

type rig struct {
	t   *testing.T
	d   *Daemon
	srv *fake
	dir string
	now time.Time
}

func newRig(t *testing.T) *rig {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv("AGY_METER_HOME", filepath.Join(home, "meter"))
	t.Setenv("PATH", "") // no agy
	dir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	os.MkdirAll(dir, 0o755)
	f := &fake{}
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	cfg := &Config{Server: s.URL, Token: "tok", Salt: []byte("salt")}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, srv: f, dir: dir, now: time.Now()}
	r.start(cfg)
	return r
}

func (r *rig) start(cfg *Config) {
	q, err := OpenQueue()
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(q.Close)
	if r.d, err = newDaemon(cfg, q, io.Discard); err != nil {
		r.t.Fatal(err)
	}
}

// run performs rounds of work, each a tick apart, and waits for background sending.
func (r *rig) run(rounds int) {
	for range rounds {
		r.d.step(context.Background(), r.now)
		if r.d.syncing {
			res := <-r.d.syncDone
			r.d.syncDone <- res
		}
		if r.d.polling {
			res := <-r.d.pollDone
			r.d.pollDone <- res
		}
		r.now = r.now.Add(tick)
	}
}

func TestDaemonReportsOnceAndSurvivesOutage(t *testing.T) {
	r := newRig(t)
	db := agydbtest.Create(t, filepath.Join(r.dir, "one.db"))
	defer db.Close()
	at := time.Now()
	db.Turn(at.Add(-time.Hour), "gemini-4-neon", "Gemini 4 Neon (High)", agydbtest.Usage{ID: "old", Input: 10, Answer: 1})
	r.run(3)
	if c := r.srv.calls(); len(c) != 1 || c[0].Acct != "" || c[0].Input != 10 || c[0].ID == "old" {
		t.Fatalf("history before the first sign-in record must be sent unattributed: %+v", c)
	}
	// The status line reports who is signed in, then the server goes away.
	TakeStatusLine([]byte(`{"email":"alex.chen@gmail.com","plan_tier":"Google AI Pro","version":"1.6.3","cwd":"/secret/project",
		"quota":{"gemini-weekly":{"remaining_fraction":0.5,"reset_time":"2036-12-28T07:50:32Z"}}}`))
	r.srv.down = true
	r.run(2)
	db.Turn(at.Add(time.Second), "gemini-4-neon", "Gemini 4 Neon (High)", agydbtest.Usage{ID: "kept", Input: 20, Answer: 2})
	db.Turn(at.Add(2*time.Second), "gemini-4-neon", "Gemini 4 Neon (High)", agydbtest.Usage{ID: "rewound", Input: 30, Answer: 3})
	r.run(2)
	db.Rewind(1) // the record is gone from disk, but it was already collected
	r.run(2)
	r.srv.down = false
	r.now = r.now.Add(20 * time.Minute)
	r.run(10) // the answer to the last attempt may only come now
	c := r.srv.calls()
	if len(c) != 3 {
		t.Fatalf("want 3 calls in total, got %+v", c)
	}
	key := r.d.cfg.AccountKey("alex.chen@gmail.com")
	if c[1].Acct != key || c[2].Acct != key || c[1].Input+c[2].Input != 50 {
		t.Errorf("%+v", c[1:])
	}
	last := r.srv.reports[len(r.srv.reports)-1]
	if len(last.Accounts) != 1 || last.Accounts[0].Email != "a***n@gmail.com" || !last.Accounts[0].Current || last.Accounts[0].Plan != "Google AI Pro" {
		t.Errorf("accounts %+v", last.Accounts)
	}
	for _, secret := range []string{"alex.chen", "SECRET", "secret", "one.db", "rewound", "exec-"} {
		if strings.Contains(r.srv.raw.String(), secret) {
			t.Errorf("%q was sent to the server", secret)
		}
	}
	// A restart must not send anything twice.
	r.start(r.d.cfg)
	r.run(3)
	if n := len(r.srv.calls()); n != 3 {
		t.Errorf("restart re-sent data: %d calls", n)
	}
}

func TestAccountSwitchAttribution(t *testing.T) {
	r := newRig(t)
	at := time.Now().Truncate(time.Second)
	r.d.setLogin(r.d.homes[0], login{ts: at.Unix(), key: "A"})
	r.d.setLogin(r.d.homes[0], login{ts: at.Unix() + 100, key: "B"})
	r.d.setLogin(r.d.homes[0], login{ts: at.Unix() + 200, key: ""}) // signed out
	db := agydbtest.Create(t, filepath.Join(r.dir, "x.db"))
	defer db.Close()
	for i, off := range []int{-1, 0, 99, 100, 199, 200} {
		db.Turn(at.Add(time.Duration(off)*time.Second), "m", "M", agydbtest.Usage{ID: string(rune('a' + i)), Input: int64(i + 1)})
	}
	r.run(2)
	got := map[int64]string{}
	for _, c := range r.srv.calls() {
		got[c.Input] = c.Acct
	}
	for in, want := range map[int64]string{1: "", 2: "A", 3: "A", 4: "B", 5: "B", 6: ""} {
		if got[in] != want {
			t.Errorf("call %d attributed to %q, want %q", in, got[in], want)
		}
	}
}

func TestAPIKeyModeAndDrift(t *testing.T) {
	r := newRig(t)
	os.WriteFile(filepath.Join(r.dir, "..", "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o644)
	db := agydbtest.Create(t, filepath.Join(r.dir, "k.db"))
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "k", Input: 1})
	db.Close()
	bad := agydbtest.Create(t, filepath.Join(r.dir, "bad.db"))
	bad.Exec("ALTER TABLE steps RENAME COLUMN metadata TO meta2")
	bad.Close()
	r.run(8)
	if c := r.srv.calls(); len(c) != 1 || c[0].Acct != api.AcctAPIKey {
		t.Errorf("%+v", c)
	}
	if p := r.srv.reports[len(r.srv.reports)-1].Problem; !strings.Contains(p, "无法识别") {
		t.Errorf("format drift was not reported: %q", p)
	}
}

func TestReadingsAreNotRepeated(t *testing.T) {
	r := newRig(t)
	push := func(sec int64, rem float64, reset int64) {
		r.d.addReadings("K", []api.Reading{{Bucket: "gemini-5h", Remaining: rem, ResetAt: reset, At: 1000 + sec}})
	}
	push(0, 0.5, 9000)
	push(2, 0.5, 9001) // same gauge, reset time jitters by a second
	push(4, 0.49, 9000)
	push(100, 0.49, 9000)
	push(400, 0.49, 9000) // unchanged, but refreshed so the server knows it is current
	if n, _ := r.d.q.pending(); n != 3 {
		t.Errorf("queued %d readings, want 3", n)
	}
}

func TestLock(t *testing.T) {
	t.Setenv("AGY_METER_HOME", t.TempDir())
	if Running() {
		t.Fatal("running before start")
	}
	release, ok, err := lock(false)
	if !ok || err != nil || !Running() {
		t.Fatal("lock not held", ok, err)
	}
	release()
	if Running() {
		t.Fatal("lock not released")
	}
}

func TestHookForcesARead(t *testing.T) {
	r := newRig(t)
	path := filepath.Join(r.dir, "open.db")
	db := agydbtest.Create(t, path)
	defer db.Close()
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "1", Input: 1})
	Kick("Stop", strings.NewReader(""))
	r.run(2)
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "2", Input: 2})
	st, _ := os.Stat(path + "-wal")
	if st == nil || st.Size() == 0 {
		t.Skip("no write-ahead log")
	}
	s, _ := agydb.StampOf(path)
	r.d.files[path].stamp = stampText(s) // as if the file system had not noticed the write
	r.run(1)
	if n := len(r.srv.calls()); n != 1 {
		t.Fatal(n)
	}
	time.Sleep(20 * time.Millisecond) // a new modification time for the kick file
	Kick("Stop", strings.NewReader("prompt"))
	r.now = r.now.Add(time.Minute)
	r.run(8)
	if n := len(r.srv.calls()); n != 2 {
		t.Errorf("a hook did not lead to a fresh read: %d calls", n)
	}
}

func TestLeaveHandsInTheRest(t *testing.T) {
	r := newRig(t)
	db := agydbtest.Create(t, filepath.Join(r.dir, "a.db"))
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "1", Input: 1})
	r.run(1)
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "2", Input: 2}) // nobody has looked at this one yet
	db.Close()
	r.d.q.Close() // the background process has ended
	if err := Leave(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := r.srv.calls(); len(c) != 2 || !r.srv.left {
		t.Errorf("calls %v, left %v", c, r.srv.left)
	}
	r.srv.down, r.srv.left = true, false
	if err := Leave(context.Background()); err == nil || r.srv.left {
		t.Error("no error although the server is down")
	}
}

// Another server knows nothing yet, so it has to get everything, and nothing twice.
func TestMovingToAnotherServer(t *testing.T) {
	r := newRig(t)
	db := agydbtest.Create(t, filepath.Join(r.dir, "a.db"))
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "1", Input: 1})
	r.run(8)
	r.srv.down = true
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "2", Input: 2}) // read, but not sent
	r.run(8)
	db.Close()
	if n, _ := r.d.q.pending(); n != 1 {
		t.Fatal("pending:", n)
	}
	first := r.srv.calls()
	r.d.q.Close()
	if err := ForgetHistory(); err != nil {
		t.Fatal(err)
	}

	other := &fake{}
	s := httptest.NewServer(other)
	defer s.Close()
	r.srv = other
	r.start(&Config{Server: s.URL, Token: "tok", Salt: []byte("another salt")})
	r.run(8)
	got := other.calls()
	ids := map[string]bool{}
	for _, c := range got {
		ids[c.ID] = true
	}
	if len(got) != 2 || len(ids) != 2 || got[0].Input+got[1].Input != 3 || ids[first[0].ID] {
		t.Errorf("%+v", got)
	}
}

// TestMain lets the test program stand in for agy when the client starts it.
func TestMain(m *testing.M) {
	if dir := os.Getenv("AGY_STANDIN"); dir != "" {
		standIn(dir, os.Args[1:])
		return
	}
	agycli.Releases = "http://127.0.0.1:1"         // no test may download the real one,
	agycli.System = func() []string { return nil } // or find it
	spareDiskMB = 0
	os.Exit(m.Run())
}

// standIn answers from files named after the data directory that is asked about. A copy of
// the program called "old..." behaves like agy 1.5.24, and so does the one of T3 Code if
// there is a file called "old-t3", or one in the directory that "older" names. With "offline"
// Google cannot be reached, and with "nameless" the address is not known, until the sign-in is
// renewed because it has "expired". The directory in "launcher" has something else. With
// "script" it is one that fails before it gets to agy.
func standIn(dir string, args []string) {
	who := "own"
	old := strings.HasPrefix(filepath.Base(os.Args[0]), "old") || exists(filepath.Join(dir, "old-t3")) && strings.Contains(os.Args[0], "antigravity-acp")
	in := func(name string) bool {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return len(b) > 0 && strings.HasPrefix(os.Args[0], string(b))
	}
	if in("launcher") {
		if args[len(args)-1] != "--version" {
			os.WriteFile(filepath.Join(dir, "window"), nil, 0o600)
		}
		os.Stdout.WriteString("1.11.2\n9d7a1c1c3a\nx64\n")
		return
	}
	if exists(filepath.Join(dir, "script")) {
		home, _ := os.UserHomeDir()
		os.Stderr.WriteString("tracer: " + filepath.Join(home, "agy") + ": Operation not permitted\nmore\n")
		os.Exit(1)
	}
	old = old || in("older")
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if v, ok := strings.CutPrefix(args[0], "--gemini_dir="); ok {
			if who = filepath.Base(v); os.Getenv("SSH_CONNECTION") == "" {
				who = "own" // what the real one does where there is a keyring
			}
		}
		if v, ok := strings.CutPrefix(args[0], "--app_data_dir="); ok && who == "own" {
			who = v
		}
		if args[0] == "--log-file" {
			args = args[1:]
		}
		args = args[1:]
	}
	email, err := os.ReadFile(filepath.Join(dir, who))
	if log := map[string]string{"usage": "asked", "login": "status"}[strings.Join(args[:min(1, len(args))], "")]; log != "" {
		if f, err := os.OpenFile(filepath.Join(dir, log), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.WriteString("x")
			f.Close()
		}
	}
	nameless := filepath.Join(dir, "nameless")
	switch cmd := strings.Join(args, " "); {
	case cmd == "--version" || len(args) == 0:
		os.Stdout.WriteString(map[bool]string{true: "1.5.24\n", false: "1.6.3\n"}[old])
	case old && cmd == "login --status":
		os.Stderr.WriteString("Error: unexpected argument \"login\".\nPrompts are read only from -p/--print\n")
		os.Exit(2)
	case (err != nil || old && who == "antigravity") && cmd == "usage --json": // cannot read what new apps store
		os.Stderr.WriteString("Error: Please sign in to view account usage. Launch the CLI without arguments to sign in.\n")
		os.Exit(1)
	case err != nil:
		os.Stderr.WriteString("Error: not signed in; run 'agy login' to sign in\n")
		os.Exit(1)
	case cmd == "login --status" && exists(filepath.Join(dir, "offline")):
		os.Stderr.WriteString("W1225 04:29:03.708586 1 composite_token_storage.go:987] something else\nError: could not verify saved credentials: " +
			`Post "https://oauth2.googleapis.com/token": dial tcp 198.18.0.1:443: connectex: No connection could be made because the target machine actively refused it.` + "\n")
		os.Exit(1)
	case cmd == "login --status" && exists(nameless):
		os.Stdout.WriteString("Signed in (Google OAuth).\n")
	case cmd == "login --status":
		os.Stdout.WriteString("Signed in as " + string(email) + " (Google OAuth).\n")
	case cmd == "usage --json" && exists(filepath.Join(dir, "refused")):
		os.Stderr.WriteString("Error: Please sign in to view account usage. Launch the CLI without arguments to sign in.\n")
		os.Exit(1)
	case cmd == "usage --json" && exists(filepath.Join(dir, "broken")):
		os.Stderr.WriteString("Error: something went wrong\n")
		os.Exit(1)
	case cmd == "usage --json":
		if exists(filepath.Join(dir, "expired")) {
			os.Remove(nameless)
		}
		b, _ := os.ReadFile(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
		if b == nil {
			b, _ = os.ReadFile(os.Getenv("AGY_STANDIN_USAGE"))
		}
		os.Stdout.Write(b)
	}
}

func TestT3CodeHasItsOwnAccount(t *testing.T) {
	r := newRig(t)
	r.d.q.Close()
	usage, _ := filepath.Abs(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
	signedIn, id := t.TempDir(), strings.Repeat("ab", 32)
	t.Setenv("AGY_STANDIN", signedIn)
	t.Setenv("AGY_STANDIN_USAGE", usage)
	who := func(home, email string) { os.WriteFile(filepath.Join(signedIn, home), []byte(email), 0o600) }
	self, _ := os.Executable()
	cfg := *r.d.cfg
	cfg.Agy = self
	who("own", "alice@gmail.com")
	r.start(&cfg)

	own := agydbtest.Create(t, filepath.Join(r.dir, "own.db"))
	defer own.Close()
	own.Turn(r.now.Add(-time.Hour), "m", "M", agydbtest.Usage{ID: "own 1", Input: 1})
	r.run(8)

	// T3 Code sets its own directory up while the client is running.
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", id, "antigravity-acp", "conversations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	who(id, "bob@gmail.com")
	t3 := agydbtest.Create(t, filepath.Join(dir, "t3.db"))
	defer t3.Close()
	r.now = r.now.Add(30 * time.Second)
	t3.Turn(r.now, "m", "M", agydbtest.Usage{ID: "t3 1", Input: 2}) // before anybody noticed the directory
	r.now = r.now.Add(time.Minute)
	r.run(8)
	own.Turn(r.now, "m", "M", agydbtest.Usage{ID: "own 2", Input: 4})
	r.run(8)

	// Somebody else signs in there; the user's own sign-in stays.
	who(id, "carol@gmail.com")
	r.now = r.now.Add(3 * time.Minute)
	t3.Turn(r.now, "m", "M", agydbtest.Usage{ID: "t3 2", Input: 8})
	own.Turn(r.now, "m", "M", agydbtest.Usage{ID: "own 3", Input: 16})
	r.run(8)

	got := map[string]int64{}
	for _, c := range r.srv.calls() {
		got[c.Acct] += c.Input
	}
	alice, bob, carol := cfg.AccountKey("alice@gmail.com"), cfg.AccountKey("bob@gmail.com"), cfg.AccountKey("carol@gmail.com")
	// "own 1" is older than the first record of who is signed in.
	if got[alice] != 4+16 || got[bob] != 2 || got[carol] != 8 || got[""] != 1 {
		t.Errorf("alice %d, bob %d, carol %d, nobody %d", got[alice], got[bob], got[carol], got[""])
	}
	quota, last := map[string]int{}, r.srv.reports[len(r.srv.reports)-1]
	for _, rep := range r.srv.reports {
		for _, q := range rep.Quota {
			quota[q.Acct]++
		}
	}
	if quota[alice] != 4 || quota[bob] != 4 || quota[carol] != 4 {
		t.Errorf("each account's four gauges are read once: %v", quota)
	}
	current := map[string]bool{}
	for _, a := range last.Accounts {
		current[a.Email] = a.Current
	}
	if len(current) != 3 || !current["a***e@gmail.com"] || current["b***b@gmail.com"] || !current["c***l@gmail.com"] {
		t.Errorf("signed in: %v", current)
	}
	if c := ReadState().Accounts; len(c) != 2 || c[0] != (AccountState{Name: "终端", Email: "a***e@gmail.com"}) || c[1] != (AccountState{Name: "T3 Code", Email: "c***l@gmail.com"}) {
		t.Errorf("status: %+v", c)
	}

	// The instance is deleted in T3 Code.
	t3.Close()
	os.RemoveAll(filepath.Join(home, ".t3", "userdata"))
	r.now = r.now.Add(2 * time.Minute)
	r.run(2)
	if ids, _ := r.d.q.homes(); len(ids) != 1 || ids[0] != "" {
		t.Errorf("still signed in: %q", ids)
	}
}

func TestT3Agy(t *testing.T) {
	base := t.TempDir()
	if p := t3Agy(base); p != "" {
		t.Error(p)
	}
	system, arch, name := runtime.GOOS, map[string]string{"amd64": "x64"}[runtime.GOARCH], "antigravity"
	if arch == "" {
		arch = runtime.GOARCH
	}
	if system == "windows" {
		system, name = "win32", "agy.exe"
	}
	root, id := filepath.Join(base, "tools", "antigravity-acp", system+"-"+arch), strings.Repeat("0a", 32)
	exe := filepath.Join(root, "versions", id, name)
	WriteFile(exe, []byte("x"), 0o755)
	WriteFile(filepath.Join(root, "active.json"), []byte(`{"releaseId":"`+id+`"}`), 0o600)
	if p := t3Agy(base); p != exe {
		t.Errorf("%q, want %q", p, exe)
	}
	WriteFile(filepath.Join(root, "active.json"), []byte(`{"releaseId":"../../../evil"}`), 0o600)
	if p := t3Agy(base); p != "" {
		t.Error("a path outside was accepted:", p)
	}
}

func TestLedgerOfTheFirstVersion(t *testing.T) {
	t.Setenv("AGY_METER_HOME", t.TempDir())
	q, err := OpenQueue()
	if err != nil {
		t.Fatal(err)
	}
	q.db.Exec(`DROP TABLE signins; CREATE TABLE logins(ts INTEGER PRIMARY KEY, key TEXT NOT NULL, email TEXT NOT NULL, plan TEXT NOT NULL);
		INSERT INTO logins VALUES(5,'k1','a***a@gmail.com',''),(9,'k2','b***b@gmail.com','pro')`)
	q.Close()
	for range 2 {
		if q, err = OpenQueue(); err != nil {
			t.Fatal(err)
		}
		l, _ := q.lastLogin("")
		at, _ := q.loginAt("")
		if l != (login{9, "k2", "b***b@gmail.com", "pro"}) || at(7) != "k1" {
			t.Errorf("%+v %q", l, at(7))
		}
		q.Close()
	}
}

// The client may be installed before anybody has signed in to agy.
func TestFirstSignIn(t *testing.T) {
	r := newRig(t)
	r.d.q.Close()
	signedIn := t.TempDir()
	t.Setenv("AGY_STANDIN", signedIn)
	self, _ := os.Executable()
	cfg := *r.d.cfg
	cfg.Agy = self
	r.start(&cfg)
	db := agydbtest.Create(t, filepath.Join(r.dir, "a.db"))
	defer db.Close()
	db.Turn(r.now.Add(-time.Hour), "m", "M", agydbtest.Usage{ID: "old", Input: 1})
	r.run(2) // nobody is signed in, and that is certain
	r.now = r.now.Add(10 * time.Minute)
	os.WriteFile(filepath.Join(signedIn, "own"), []byte("alice@gmail.com"), 0o600)
	db.Turn(r.now, "m", "M", agydbtest.Usage{ID: "first", Input: 2})
	r.now = r.now.Add(5 * time.Second) // agy is asked only after the call
	r.run(8)
	got := map[string]int64{}
	for _, c := range r.srv.calls() {
		got[c.Acct] += c.Input
	}
	if got[cfg.AccountKey("alice@gmail.com")] != 2 || got[""] != 1 {
		t.Errorf("%v", got)
	}
}

// place puts the test program where an agy is expected.
func place(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" && !strings.HasSuffix(path, ".exe") {
		path += ".exe"
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err == nil {
		err = WriteFile(path, b, 0o755)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Who only uses the IDE has no agy on the PATH. The IDE brings one, and its sign-in is not
// that of the CLI.
func TestIDEWithoutTheCLI(t *testing.T) {
	r := newRig(t)
	r.d.q.Close()
	usage, _ := filepath.Abs(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
	signedIn := t.TempDir()
	t.Setenv("AGY_STANDIN", signedIn)
	t.Setenv("AGY_STANDIN_USAGE", usage)
	home, _ := os.UserHomeDir()
	place(t, filepath.Join(home, ".gemini", "bin", "agy"))
	os.WriteFile(filepath.Join(signedIn, "antigravity"), []byte("ide@gmail.com"), 0o600)
	dir := filepath.Join(home, ".gemini", "antigravity", "conversations")
	os.MkdirAll(dir, 0o755)
	r.start(r.d.cfg)
	r.run(1)
	db := agydbtest.Create(t, filepath.Join(dir, "a.db"))
	defer db.Close()
	db.Turn(r.now, "m", "M", agydbtest.Usage{ID: "1", Input: 7})
	r.run(8)

	c, key := r.srv.calls(), r.d.cfg.AccountKey("ide@gmail.com")
	if len(c) != 1 || c[0].Acct != key {
		t.Errorf("%+v", c)
	}
	n := 0
	for _, rep := range r.srv.reports {
		for _, q := range rep.Quota {
			if q.Acct == key {
				n++
			}
		}
	}
	if n != 4 {
		t.Errorf("%d gauges", n)
	}
	if s := ReadState(); len(s.Accounts) != 1 || s.Accounts[0] != (AccountState{Name: "App、IDE", Email: "i***e@gmail.com"}) || s.Problem != "" {
		t.Errorf("%+v", s)
	}
	var out strings.Builder
	if err := Doctor(context.Background(), &out); err != nil || !strings.Contains(out.String(), "账号：i***e@gmail.com") || !strings.Contains(out.String(), "额度：4 个窗口") {
		t.Errorf("%v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "ide@gmail.com") || strings.Contains(out.String(), home) {
		t.Errorf("private data in the output:\n%s", out.String())
	}
}

func TestOldAgy(t *testing.T) {
	r := newRig(t)
	r.d.q.Close()
	usage, _ := filepath.Abs(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
	signedIn := t.TempDir()
	t.Setenv("AGY_STANDIN", signedIn)
	t.Setenv("AGY_STANDIN_USAGE", usage)
	old := filepath.Join(t.TempDir(), "old-agy")
	place(t, old)
	if runtime.GOOS == "windows" {
		old += ".exe"
	}
	cfg := *r.d.cfg
	cfg.Agy = old
	db := agydbtest.Create(t, filepath.Join(r.dir, "a.db"))
	defer db.Close()
	db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: "1", Input: 1})

	r.start(&cfg)
	r.run(3)
	if s := ReadState(); s.Problem != "" || len(s.Accounts) != 1 || s.Accounts[0].Note != "" {
		t.Errorf("nobody is signed in, which is no problem: %+v", s)
	}
	r.d.q.Close()

	os.WriteFile(filepath.Join(signedIn, "own"), []byte("alice@gmail.com"), 0o600)
	r.start(&cfg)
	r.run(1)
	r.download()
	if s := ReadState(); !strings.Contains(s.Problem, "终端") || !strings.Contains(s.Problem, "1.5.24 太旧") || !strings.Contains(s.Problem, "agy-meter agy") || len(s.Accounts) != 1 || s.Accounts[0].Note == "" {
		t.Errorf("somebody is, but this agy cannot tell who, and the user has to decide: %+v", s)
	}
	r.d.q.Close()
	cfg.AgyChoice = AgyPrivate
	r.start(&cfg)
	r.run(1)
	r.download()
	if s := ReadState(); !strings.Contains(s.Problem, "获取新版失败") {
		t.Errorf("there is no way to get another one: %+v", s)
	}
	r.d.q.Close()

	home, _ := os.UserHomeDir()
	place(t, filepath.Join(home, ".gemini", "bin", "agy")) // the IDE has a newer one
	r.start(&cfg)
	r.run(3)
	if s := ReadState(); s.Problem != "" || len(s.Accounts) != 1 || s.Accounts[0].Email != "a***e@gmail.com" {
		t.Errorf("the newer agy can: %+v", s)
	}
}

// download waits until the client has fetched an agy for itself, or failed to.
func (r *rig) download() {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); r.d.spare.busy(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatal("the download does not end")
		}
	}
	r.run(16)
}

// A Windows machine as reported: the App is signed in, which brings no agy, and the one of
// T3 Code is too old to say who is signed in or to read what the App stores.
func TestAppWithAnOldAgyOnly(t *testing.T) {
	r := newRig(t)
	r.d.q.Close()
	usage, _ := filepath.Abs(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
	signedIn := t.TempDir()
	t.Setenv("AGY_STANDIN", signedIn)
	t.Setenv("AGY_STANDIN_USAGE", usage)
	home, _ := os.UserHomeDir()

	id, release := strings.Repeat("5e", 32), strings.Repeat("c4", 32)
	system, arch, name := runtime.GOOS, runtime.GOARCH, "antigravity"
	if system == "windows" {
		system, name = "win32", "agy.exe"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	tools := filepath.Join(home, ".t3", "tools", "antigravity-acp", system+"-"+arch)
	place(t, filepath.Join(tools, "versions", release, name))
	WriteFile(filepath.Join(tools, "active.json"), []byte(`{"releaseId":"`+release+`"}`), 0o600)
	WriteFile(filepath.Join(signedIn, "old-t3"), nil, 0o600)
	WriteFile(filepath.Join(signedIn, "antigravity"), []byte("app@gmail.com"), 0o600)
	WriteFile(filepath.Join(signedIn, id), []byte("other@gmail.com"), 0o600)

	self, _ := os.Executable()
	program, _ := os.ReadFile(self)
	sum := sha512.Sum512(program)
	var asked atomic.Int32
	gate := make(chan struct{})
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if asked.Add(1); q.URL.Path == "/agy" {
			<-gate
			w.Write(program)
			return
		}
		json.NewEncoder(w).Encode(agycli.Release{Version: "1.6.3", URL: srv.URL + "/agy", SHA512: hex.EncodeToString(sum[:])})
	}))
	defer srv.Close()
	defer func(old string) { agycli.Releases = old }(agycli.Releases)
	agycli.Releases = srv.URL

	app := filepath.Join(home, ".gemini", "antigravity", "conversations")
	t3 := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", id, "antigravity-acp", "conversations")
	for i, dir := range []string{app, t3} {
		os.MkdirAll(dir, 0o755)
		db := agydbtest.Create(t, filepath.Join(dir, "a.db"))
		defer db.Close()
		db.Turn(time.Now(), "m", "M", agydbtest.Usage{ID: strconv.Itoa(i), Input: 1})
		os.Chtimes(filepath.Join(dir, "a.db"), time.Time{}, time.Now().Add(-30*24*time.Hour))
		os.Chtimes(filepath.Join(dir, "a.db-wal"), time.Time{}, time.Now().Add(-30*24*time.Hour))
		os.Chtimes(filepath.Join(dir, "a.db-shm"), time.Time{}, time.Now().Add(-30*24*time.Hour))
	}
	r.start(r.d.cfg)
	r.run(3)
	if asked.Load() != 0 {
		t.Error("downloaded for an app that nobody uses any more")
	}
	r.d.q.Close()

	cfg := *r.d.cfg
	os.Chtimes(filepath.Join(app, "a.db"), time.Time{}, time.Now())
	r.start(&cfg)
	r.run(3)
	if s := ReadState(); asked.Load() != 0 || !strings.Contains(s.Problem, "agy-meter agy") {
		t.Errorf("nothing may happen before the user has decided: %+v", s)
	}
	if old := OldAgy(context.Background(), &cfg); len(old) != 1 || old[0].Name != "App、IDE" {
		t.Errorf("%+v", old) // T3 Code was not used for a month
	}
	r.d.q.Close()
	cfg.AgyChoice = AgyPrivate
	r.start(&cfg)
	r.run(1)
	if s := ReadState(); s.Problem != "" || len(s.Accounts) != 2 || !strings.Contains(s.Accounts[0].Note, "正在下载") {
		t.Errorf("while downloading: %+v", s)
	}
	close(gate)
	r.download()
	want := []AccountState{{Name: "App、IDE", Email: "a***p@gmail.com"}, {Name: "T3 Code", Email: "o***r@gmail.com"}}
	if s := ReadState(); !slices.Equal(s.Accounts, want) || s.Problem != "" {
		t.Errorf("%+v", s)
	}
	n := map[string]int{}
	for _, rep := range r.srv.reports {
		for _, q := range rep.Quota {
			n[q.Acct]++
		}
	}
	if n[r.d.cfg.AccountKey("app@gmail.com")] != 4 || n[r.d.cfg.AccountKey("other@gmail.com")] != 4 {
		t.Errorf("gauges by account: %v", n)
	}
	if asked.Load() != 2 {
		t.Errorf("%d requests for one download", asked.Load())
	}
	if p := spareAgy(); p != filepath.Join(Home(), "agy", "1.6.3", agyName()) {
		t.Error(p)
	}
	r.d.q.Close()

	// The other choice puts the command line version where its own installer would.
	os.RemoveAll(filepath.Join(Home(), "agy"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	cfg.AgyChoice = AgyUpdate
	r.start(&cfg)
	r.run(1)
	r.download()
	if s := ReadState(); !slices.Equal(s.Accounts, want) || s.Problem != "" || !exists(agycli.Place()) || spareAgy() != "" {
		t.Errorf("%+v", s)
	}
	r.d.q.Close()

	// A copy that nobody needs any more goes again.
	place(t, filepath.Join(Home(), "agy", "1.6.3", "agy"))
	r.start(&cfg)
	r.run(3)
	r.now = r.now.Add(2 * time.Minute)
	r.run(3)
	if spareAgy() != "" {
		t.Error("the client's own copy was kept although the machine has a newer agy")
	}
	r.d.q.Close()

	// Signed in without a keyring, the App stores what agy never looks at.
	os.Remove(filepath.Join(signedIn, "antigravity"))
	WriteFile(filepath.Join(home, ".gemini", "jetski-standalone-oauth-token"), nil, 0o600)
	r.now = r.now.Add(time.Hour)
	r.start(r.d.cfg)
	r.run(3)
	if s := ReadState(); !strings.Contains(s.Problem, " App、IDE 里登录的账号，仍按原来的统计：应用把登录存在单独的文件里") {
		t.Errorf("%+v", s)
	}
}

func TestWhichProgram(t *testing.T) {
	r := newRig(t)
	home, _ := os.UserHomeDir()
	id := strings.Repeat("5e", 32)
	want := map[string]string{}
	n := 0
	add := func(origin int, app string, dir ...string) {
		n++
		p := filepath.Join(append([]string{home}, append(dir, "conversations", "c"+strconv.Itoa(n)+".db")...)...)
		os.MkdirAll(filepath.Dir(p), 0o755)
		db := agydbtest.Create(t, p)
		t.Cleanup(db.Close)
		if origin >= 0 {
			db.StartedBy(origin)
		}
		call := "call" + strconv.Itoa(n)
		db.Turn(r.now, "m", "M", agydbtest.Usage{ID: call, Input: 1})
		want[r.d.cfg.callID(call)] = app
	}
	add(17, api.AppCLI, ".gemini", "antigravity-cli")
	add(-1, api.AppCLI, ".gemini", "antigravity-cli") // an old conversation does not say
	add(1, api.AppDesk, ".gemini", "antigravity")
	add(22, api.AppVSCode, ".gemini", "antigravity")
	add(23, api.AppVS, ".gemini", "antigravity")
	add(1, api.AppIDE, ".gemini", "antigravity-ide")
	add(17, api.AppACP, ".gemini", "antigravity-acp")
	add(17, api.AppT3, ".t3", "userdata", "providers", "antigravity", id, "antigravity-acp")
	r.d.q.Close()
	r.start(r.d.cfg)
	r.run(8)
	got := map[string]string{}
	for _, c := range r.srv.calls() {
		got[c.ID] = c.App
	}
	if !maps.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}

	// Up to 0.2.0 nobody asked. The first start afterwards sends everything once more.
	r.d.q.db.Exec(`ALTER TABLE calls DROP COLUMN app`)
	r.d.q.Close()
	before := len(r.srv.calls())
	r.now = r.now.Add(time.Hour)
	r.start(r.d.cfg)
	r.run(12)
	again := r.srv.calls()[before:]
	if len(again) != n {
		t.Fatalf("%d of %d calls were sent again", len(again), n)
	}
	for _, c := range again {
		if want[c.ID] != c.App {
			t.Errorf("%+v", c)
		}
	}
	r.d.q.Close()
	r.now = r.now.Add(time.Hour)
	r.start(r.d.cfg)
	r.run(12)
	if len(r.srv.calls()) != before+n {
		t.Error("sent more than once more")
	}
}
