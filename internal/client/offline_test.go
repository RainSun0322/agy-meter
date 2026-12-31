//go:build offline

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/agydb/agydbtest"
	"agy-meter/internal/api"
	"agy-meter/internal/offline"
)

// offlineRig is a machine without the ordinary client, on which two windows are running: that of
// Gemini began on 2026-12-19 at 21:52 UTC, and that of Claude and GPT on 2026-12-21 at 07:11.
type offlineRig struct {
	t         *testing.T
	home, own string // conversations of the CLI
	signedIn  string
	work      string
	now       time.Time
}

func newOfflineRig(t *testing.T) *offlineRig {
	home := t.TempDir()
	usage, _ := filepath.Abs(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
	r := &offlineRig{t: t, home: home, own: filepath.Join(home, ".gemini", "antigravity-cli", "conversations"), signedIn: t.TempDir(), work: t.TempDir(),
		now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "LOCALAPPDATA": filepath.Join(home, "local"), "AGY_METER_HOME": filepath.Join(home, "meter"),
		"PATH": "", "T3CODE_HOME": "", "AGY_STANDIN": r.signedIn, "AGY_STANDIN_USAGE": usage} {
		t.Setenv(k, v)
	}
	os.MkdirAll(r.own, 0o755)
	t.Chdir(r.work)
	was := time.Local
	time.Local = time.FixedZone("test", 8*3600)
	t.Cleanup(func() { time.Local = was })
	return r
}

func (r *offlineRig) who(home, email string) {
	os.WriteFile(filepath.Join(r.signedIn, home), []byte(email), 0o600)
}

// use makes a call at each of the times, in UTC. Its id is the time.
func (r *offlineRig) use(dir, label string, times ...string) {
	r.t.Helper()
	os.MkdirAll(dir, 0o755)
	db := agydbtest.Create(r.t, filepath.Join(dir, strings.ReplaceAll(label, " ", "")+times[0][:2]+".db"))
	defer db.Close()
	for i, x := range times {
		at, err := time.Parse("2006-01-02 15:04", "2026-"+x)
		if err != nil {
			r.t.Fatal(err)
		}
		db.Turn(at, strings.ToLower(strings.ReplaceAll(label, " ", "-")), label, agydbtest.Usage{ID: label[:1] + " " + x, Input: int64(1000 + i), CacheRead: 2, Answer: 3})
	}
}

// run returns what the program says, and the file that it has written, if any.
func (r *offlineRig) run(e Export, answers string) (string, *offline.File) {
	r.t.Helper()
	before, _ := filepath.Glob(filepath.Join(r.work, "*"))
	var out strings.Builder
	e.In, e.Say, e.now = strings.NewReader(answers), &out, r.now
	if err := e.Run(context.Background()); err != nil {
		return out.String() + "ERROR " + err.Error(), nil
	}
	after, _ := filepath.Glob(filepath.Join(r.work, "*"))
	new := slices.DeleteFunc(after, func(p string) bool { return slices.Contains(before, p) })
	if len(new) != 1 {
		return out.String(), nil
	}
	b, _ := os.ReadFile(new[0])
	f, err := offline.Read(strings.NewReader(string(b)))
	if err != nil {
		r.t.Fatal(err)
	}
	for _, text := range []string{out.String(), string(b)} { // only the masked ones may show
		if strings.Contains(text, "alice@") || strings.Contains(text, "bob@") || strings.Contains(text, r.home) {
			r.t.Errorf("private data in %s", text)
		}
	}
	return out.String(), f
}

// ids returns the calls of an account, given by its masked address or by how calls name it.
func ids(f *offline.File, who string) (out []string) {
	if f == nil {
		return []string{"no file"}
	}
	for _, a := range f.Accounts {
		if a.Email == who {
			who = a.Key
		}
	}
	for _, c := range f.Usage {
		if c.Acct == who {
			out = append(out, c.ID)
		}
	}
	return
}

func (r *offlineRig) want(what string, got []string, want ...string) {
	r.t.Helper()
	if !slices.Equal(got, want) {
		r.t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func TestExportsTheLastWeek(t *testing.T) {
	r := newOfflineRig(t)
	place(t, filepath.Join(r.home, ".local", "bin", "agy"))
	r.who("own", "alice@gmail.com")
	// The window before began on the 12th at 10:00, with the first use after the one before that.
	r.use(r.own, "Gemini 4 Neon", "12-05 09:00", "12-12 10:00", "12-15 12:00", "12-19 09:00", "12-20 08:00", "12-24 11:00")
	r.use(r.own, "Claude Opus 5.5", "12-13 09:00", "12-18 08:00", "12-21 06:00", "12-21 08:00")

	said, f := r.run(Export{Device: "PC 1"}, "\n")
	r.want("calls", ids(f, "1"), "G 12-12 10:00", "G 12-15 12:00", "C 12-18 08:00", "G 12-19 09:00", "C 12-21 06:00")
	for _, x := range []string{"上一个 7d 额度周期", "a***e@gmail.com", "Gemini      2026-12-12 18:00 – 2026-12-19 18:00", "3 次调用", "Claude/GPT  2026-12-14 15:11 – 2026-12-21 15:11", "2 次调用"} {
		if !strings.Contains(said, x) {
			t.Errorf("%q is missing in\n%s", x, said)
		}
	}
	h := f.Head
	if len(h.Accounts) != 1 || h.Accounts[0] != (api.Account{Key: "1", Email: "a***e@gmail.com", Current: true}) || h.Device != "PC 1" || h.MadeAt != r.now.Unix() || h.Problem != "" {
		t.Errorf("%+v", h)
	}
	if len(h.Quota) != 4 || h.Quota[0].Acct != "1" || h.Quota[0].At != r.now.Unix() || h.Quota[0].ResetAt == 0 || h.Quota[0].Window == "" {
		t.Errorf("%+v", h.Quota)
	}
	if first := time.Unix(h.From, 0).UTC().Format("01-02 15:04:05"); first != "12-12 10:00:00" || h.To != time.Date(2026, 12, 21, 7, 11, 2, 0, time.UTC).Unix() {
		t.Errorf("from %s to %v", first, time.Unix(h.To, 0).UTC())
	}
	if c := f.Usage[0]; c.Model != "gemini-4-neon" || c.Label != "Gemini 4 Neon" || c.Input != 1001 || c.CacheRead != 2 || c.Output != 3 || c.App != api.AppCLI {
		t.Errorf("%+v", c)
	}
	if _, err := os.Stat("agy-meter-PC-1-20261212-20261221.jsonl"); err != nil {
		t.Error(err)
	}
	if exists(Home()) {
		t.Error("something was left behind")
	}

	// Again, with dates of one's own. Nothing is replaced.
	said, f = r.run(Export{Device: "PC 1"}, "nonsense\n2026-12-21 2026-12-20\n2026-12-20 2026-12-21\n\n")
	r.want("calls of two days", ids(f, "1"), "G 12-20 08:00", "C 12-21 06:00", "C 12-21 08:00")
	if !strings.Contains(said, "请按 2026-12-01 2026-12-07 这样的格式") || !strings.Contains(said, "开始时间要早于结束时间") || !strings.Contains(said, "2026-12-20 00:00 – 2026-12-22 00:00") {
		t.Error(said)
	}
	from, to, _ := Dates("2026-12-12 18:00 2026-12-12 18:01", r.now)
	_, f = r.run(Export{Device: "PC 1", From: from, To: to, Yes: true}, "")
	r.want("one minute", ids(f, "1"), "G 12-12 10:00")
	_, f = r.run(Export{Device: "PC 1", From: from, To: to, Yes: true}, "")
	if _, err := os.Stat("agy-meter-PC-1-20261212-20261212-2.jsonl"); err != nil || f == nil {
		t.Error("the second file of the same time:", err)
	}
	for _, x := range []struct {
		e       Export
		answers string
		want    string
	}{{Export{}, "n\n", "没有导出"}, {Export{}, "", "没有导出"}, {Export{From: to, To: to.Add(time.Minute)}, "\n", "没有导出"}, {Export{From: to, To: to.Add(time.Minute), Yes: true}, "", "ERROR 没有可以导出的用量"},
		{Export{Out: "agy-meter-PC-1-20261212-20261221.jsonl", Yes: true}, "", "已存在"}} {
		if said, f := r.run(x.e, x.answers); f != nil || !strings.Contains(said, x.want) {
			t.Errorf("%+v: %s", x.e, said)
		}
	}
	if said, f := r.run(Export{Out: "own name.txt", Yes: true}, ""); f == nil || !exists("own name.txt") {
		t.Error(said)
	}
	os.Mkdir("dir", 0o755)
	if said, _ := r.run(Export{Out: "dir", Device: "x", Yes: true}, ""); !exists(filepath.Join("dir", "agy-meter-x-20261212-20261221.jsonl")) {
		t.Error(said)
	}

	// Somebody presses Ctrl+C, while the conversations are read or at the question.
	for at, want := range map[string]string{"正在读取": "已取消，没有导出", "按回车导出": "<nil>"} {
		ctx, cancel := context.WithCancel(context.Background())
		in, _ := io.Pipe()
		out := &watcher{text: at, seen: cancel}
		if err := (&Export{Out: "cancelled", In: in, Say: out, now: r.now}).Run(ctx); fmt.Sprint(err) != want || exists("cancelled") {
			t.Errorf("at %s: %v\n%s", at, err, out)
		}
	}
}

// watcher does something once a text has been written.
type watcher struct {
	strings.Builder
	text string
	seen func()
}

func (w *watcher) Write(b []byte) (int, error) {
	n, err := w.Builder.Write(b)
	if strings.Contains(w.String(), w.text) {
		w.seen()
	}
	return n, err
}

// The terminal, T3 Code and the App can each have an account of their own, or the same one.
func TestExportsEveryAccount(t *testing.T) {
	r := newOfflineRig(t)
	place(t, filepath.Join(r.home, ".local", "bin", "agy"))
	id := strings.Repeat("ab", 32)
	t3 := filepath.Join(r.home, ".t3", "userdata", "providers", "antigravity", id, "antigravity-acp", "conversations")
	app := filepath.Join(r.home, ".gemini", "antigravity", "conversations")
	r.use(r.own, "Gemini 4 Neon", "12-14 09:00")
	r.use(t3, "Gemini 4 Carbon", "12-15 09:00")
	r.use(app, "Gemini 4 Helium", "12-16 09:00")
	r.use(app, "Gemini 4 Neon", "12-14 09:00") // a copy of the first one
	r.who("own", "alice@gmail.com")
	r.who(id, "bob@gmail.com")
	r.who("antigravity", "Alice@gmail.com")
	_, f := r.run(Export{}, "\n")
	r.want("alice", ids(f, "a***e@gmail.com"), "G 12-14 09:00", "G 12-16 09:00")
	r.want("bob", ids(f, "b***b@gmail.com"), "G 12-15 09:00")
	if len(f.Accounts) != 2 || f.Accounts[1].Email != "b***b@gmail.com" || len(f.Quota) != 8 || f.Usage[1].App != api.AppT3 || f.Usage[2].App != api.AppDesk {
		t.Errorf("%+v", f.Head)
	}

	// Nobody is signed in to the App. The user may say who it was.
	os.Remove(filepath.Join(r.signedIn, "antigravity"))
	said, f := r.run(Export{}, "\nno address\ncarol@example.com\n")
	r.want("carol", ids(f, "c***l@e***.com"), "G 12-16 09:00")
	if len(f.Accounts) != 3 || !strings.Contains(said, "未知账号（App、IDE：没有登录）") || strings.Contains(said, "carol") || f.Problem != "" {
		t.Errorf("%s\n%+v", said, f.Head)
	}
	_, f = r.run(Export{}, "\nbob@gmail.com\n")
	r.want("bob again", ids(f, "b***b@gmail.com"), "G 12-15 09:00", "G 12-16 09:00")
	_, f = r.run(Export{}, "\n\n")
	r.want("nobody", ids(f, ""), "G 12-16 09:00")
	if f.Problem != "不知道 App、IDE 里登录的账号：没有登录" {
		t.Errorf("%q", f.Problem)
	}

	os.WriteFile(filepath.Join(r.home, ".gemini", "antigravity-cli", "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o600)
	os.WriteFile(filepath.Join(app, "broken.db"), []byte("SQLite format 3\x00 but nothing more"), 0o600)
	said, f = r.run(Export{Yes: true}, "")
	r.want("API key", ids(f, api.AcctAPIKey), "G 12-14 09:00")
	if !strings.Contains(said, "1 个会话读不出来") || !strings.Contains(f.Problem, "1 个会话读不出来") {
		t.Errorf("%s\n%q", said, f.Problem)
	}
}

// Without an agy that knows the quota, nobody can tell when the week began.
func TestExportsWithoutAgy(t *testing.T) {
	r := newOfflineRig(t)
	r.use(r.own, "Gemini 4 Neon", "12-16 09:00", "12-18 09:00", "12-24 11:59")
	said, f := r.run(Export{}, "\nalice@gmail.com\n")
	r.want("7 days", ids(f, "1"), "G 12-18 09:00", "G 12-24 11:59")
	if !strings.Contains(said, "没有查到额度周期，改为最近 7 天  2026-12-17 20:00 – 2026-12-24 20:00") || !strings.Contains(said, "没有找到 agy 程序") {
		t.Error(said)
	}

	// Somebody is signed in, but Google cannot be asked.
	place(t, filepath.Join(r.home, ".local", "bin", "agy"))
	r.who("own", "alice@gmail.com")
	os.WriteFile(filepath.Join(r.signedIn, "broken"), nil, 0o600)
	said, f = r.run(Export{}, "\n")
	r.want("7 days", ids(f, "a***e@gmail.com"), "G 12-18 09:00", "G 12-24 11:59")
	if !strings.Contains(said, "a***e@gmail.com（查不到额度：agy usage：something went wrong）") || len(f.Quota) != 0 || f.Problem != "" {
		t.Error(said, f.Head)
	}
	os.RemoveAll(r.own)
	if said, _ := r.run(Export{}, "\n"); !strings.Contains(said, "没有找到用量记录") {
		t.Error(said)
	}
}

func TestWeekBefore(t *testing.T) {
	const day = 86400
	for name, x := range map[string]struct {
		used []int64
		ends int64
		want span
	}{
		"used all the time":        {[]int64{0, 1 * day, 2 * day, 3 * day, 4 * day, 5 * day, 6 * day, 7 * day, 8 * day, 9 * day}, 16 * day, span{2 * day, 9 * day}},
		"with a rest in between":   {[]int64{1 * day, 5 * day, 11 * day}, 18 * day, span{1 * day, 8 * day}},
		"a short while before":     {[]int64{3*day + 100, 9 * day, 11 * day}, 18 * day, span{3*day + 100, 10*day + 100}},
		"two windows before":       {[]int64{0, 1 * day, 7*day + 5, 8 * day, 14*day + 10}, 21*day + 10, span{7*day + 5, 14*day + 5}},
		"a clock that is behind":   {[]int64{4 * day, 11*day - 60, 12 * day}, 18 * day, span{4 * day, 11 * day}},
		"nothing before":           {[]int64{11 * day}, 18 * day, span{4 * day, 11 * day}},
		"none is running":          {[]int64{1 * day, 11 * day, 12 * day}, 0, span{8 * day, 15 * day}},
		"none is running for long": {[]int64{1 * day, 2 * day}, 0, span{1 * day, 8 * day}},
	} {
		if got := weekBefore(x.used, x.ends, 15*day); got != x.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// Whoever exports once in every window hands over everything, and nothing of the running one.
func TestWeeksLeaveNothingOut(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 1))
	for range 300 {
		var times, windows []int64 // the latter are when they began
		at := int64(1e9)
		for range 200 {
			at += 60 + r.Int64N([]int64{3600, 3600, 12 * 3600, 3 * 86400, 10 * 86400}[r.IntN(5)])
			if times = append(times, at); len(windows) == 0 || at >= windows[len(windows)-1]+week {
				windows = append(windows, at)
			}
		}
		for i, began := range windows[1:] {
			now := began + r.Int64N(week)
			n, _ := slices.BinarySearch(times, now+1)
			s := weekBefore(times[:n], began+week, now)
			if s.from > windows[i] || s.to > began || s.to-s.from != week && s.to != began {
				t.Fatalf("the window from %d, exported in the one from %d: %+v", windows[i], began, s)
			}
			for _, x := range times[:n] {
				if x >= windows[i] && x < began && (x < s.from || x >= s.to) {
					t.Fatalf("%d is missing: the window from %d, exported in the one from %d: %+v", x, windows[i], began, s)
				}
			}
		}
	}
}

func TestDates(t *testing.T) {
	was := time.Local
	time.Local = time.UTC
	defer func() { time.Local = was }()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"2026-12-01 2026-12-07": "2026-12-01T00:00 2026-12-08T00:00", "2026/12/1 2026.12.31": "2026-12-01T00:00 2027-01-01T00:00",
		"2026-12-01 09:30 2026-12-01 10:00": "2026-12-01T09:30 2026-12-01T10:00", "2026-12-01": "2026-12-01T00:00 2026-12-24T12:00",
		"2026-02-31 2026-03-01": "", "2026-13-01 2026-12-07": "", "2026-12-07 2026-12-01": "", "yesterday": "", "": "", "2026-12-01 to 2026-12-07": "", "2026-12-01 25:00 2026-12-07": "",
	} {
		from, to, err := Dates(in, now)
		if got := from.Format("2006-01-02T15:04 ") + to.Format("2006-01-02T15:04"); want == "" && err == nil || want != "" && got != want {
			t.Errorf("%q: %s, %v", in, got, err)
		}
	}
}

// The file is text that anybody can read.
func TestFileIsReadable(t *testing.T) {
	r := newOfflineRig(t)
	r.use(r.own, "Gemini 4 Neon", "12-24 09:00")
	r.run(Export{Yes: true, Out: "f"}, "")
	b, _ := os.ReadFile("f")
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var call map[string]any
	if len(lines) != 3 || json.Unmarshal([]byte(lines[1]), &call) != nil || call["id"] != "G 12-24 09:00" || call["input"] != 1000. {
		t.Errorf("%s", b)
	}
	if strings.Contains(string(b), "SECRET") || strings.Contains(string(b), r.home) {
		t.Errorf("%s", b)
	}
}
