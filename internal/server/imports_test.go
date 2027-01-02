package server

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
	"agy-meter/internal/offline"
)

// used is a call as agy knows it. It is reported with another id than the one it has in a file.
func (w *world) used(n int, at time.Time, acct, model string, in int64) api.Call {
	return api.Call{ID: fmt.Sprintf("response-%d", n), TS: at.Unix(), Acct: acct, Model: model, Label: model, Input: in, Output: 1, App: api.AppCLI}
}

func (w *world) reported(user int64, c api.Call) api.Call {
	var salt []byte
	if err := w.s.db.QueryRow(`SELECT salt FROM users WHERE id=?`, user).Scan(&salt); err != nil {
		w.t.Fatal(err)
	}
	if c.ID = hex.EncodeToString(offline.CallID(salt, c.ID)); c.Acct != "" {
		c.Acct = key(c.Acct)
	}
	return c
}

// file is what the offline program writes. The accounts of the calls are names, like "main".
func (w *world) file(device string, calls ...api.Call) *offline.File {
	f := &offline.File{Head: offline.Head{MadeAt: w.now.Unix(), From: w.now.Unix() - 400*86400, To: w.now.Unix(), Device: device, Client: api.Client{Version: "0.4.0", OS: "windows", Arch: "amd64"}}}
	keys := map[string]string{"": "", api.AcctAPIKey: api.AcctAPIKey}
	for _, c := range calls {
		if _, known := keys[c.Acct]; !known {
			a := acct(c.Acct, true)
			keys[c.Acct] = fmt.Sprint(len(keys) - 1)
			a.Key = keys[c.Acct]
			f.Accounts = append(f.Accounts, a)
		}
		c.Acct = keys[c.Acct]
		f.Usage = append(f.Usage, c)
	}
	return f
}

func (w *world) send(b *browser, query string, f *offline.File) (code int, text string) {
	w.t.Helper()
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		w.t.Fatal(err)
	}
	return b.do("POST", "/api/admin/imports?"+query, buf.String())
}

func (w *world) bring(owner int64, f *offline.File, to ...string) {
	w.t.Helper()
	query := fmt.Sprint("owner=", owner)
	for _, x := range to {
		query += "&to=" + x
	}
	if code, text := w.send(w.admn, query, f); code != 200 {
		w.t.Fatal(code, text)
	}
}

func (w *world) look(query string, f *offline.File) (a arrival) {
	w.t.Helper()
	var buf bytes.Buffer
	f.Write(&buf)
	w.admn.ok("POST", "/api/admin/imports?dry=1&"+query, buf.String(), &a)
	return
}

type imported struct {
	ID, Calls, Tokens int64
	User, Device      string
	Undone            int64 `json:"undone_at"`
}

func (w *world) imports() (out []imported) {
	w.t.Helper()
	w.admn.ok("GET", "/api/admin/imports", "", &out)
	return
}

// dump is everything that is counted, one line for each row of a query.
func (w *world) dump(query string) string {
	w.t.Helper()
	rows, err := w.s.db.Query(query)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out strings.Builder
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			w.t.Fatal(err)
		}
		fmt.Fprintln(&out, vals...)
	}
	return out.String()
}

const everything_ = `SELECT (SELECT group_concat(name||user_id) FROM (SELECT * FROM devices ORDER BY id)),(SELECT group_concat(key||email||pool_id) FROM (SELECT * FROM accounts ORDER BY id)),(SELECT group_concat(name) FROM pools),
	(SELECT group_concat(t||device_id||account_id||model||calls||input) FROM usage),(SELECT group_concat(hex(id)||app) FROM seen),(SELECT group_concat(device_id||account_id||at) FROM last_call),
	(SELECT group_concat(account_id||bucket||remaining||at) FROM quota),(SELECT group_concat(account_id||bucket||reset_at||at) FROM weeks),(SELECT group_concat(account_id||bucket||remaining||at) FROM levels),(SELECT group_concat(device_id||account_id||current) FROM device_accounts),(SELECT count(*) FROM import_calls),
	(SELECT group_concat(model||name) FROM models)`

func TestImport(t *testing.T) {
	w := newWorld(t)
	_, bob := w.sub("bob", "")
	w.device(0, "pc").send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 1000, 1)}})
	before := w.dump(everything_)

	at := w.now.Add(-3 * 24 * time.Hour)
	f := w.file("DESKTOP-1", w.used(1, at, "work", "gemini-4-neon", 1e6), w.used(2, at, "work", "claude-opus-5-5", 2e6), w.used(3, at.Add(time.Hour), "", "gemini-4-neon", 3e6), w.used(4, at, api.AcctAPIKey, "gemini-4-neon", 4e6))
	f.Problem = "something"
	a := w.look("", f)
	if a.Owner != 0 || len(a.Users) != 2 || a.Users[1] != (choice{bob, "bob"}) || a.Calls != 4 || a.Device != "DESKTOP-1" || a.Problem != "something" || a.OS != "windows" {
		t.Errorf("nobody can tell whose it is: %+v", a)
	}
	a = w.look(fmt.Sprint("owner=", bob), f)
	if a.Owner != bob || a.Fresh.Calls != 4 || a.Fresh.Input != 1e7 || !near(a.Fresh.USD, 8*3+2*4+3*15e-6+20e-6) || len(a.Known) != 0 ||
		len(a.Accounts) != 2 || *a.Accounts[0] != (destination{Key: "1", Email: "w***k@gmail.com", Calls: 2, Tokens: 3e6 + 2}) || *a.Accounts[1] != (destination{Calls: 1, Tokens: 3e6 + 1}) {
		t.Errorf("%+v %+v %+v", a, a.Accounts[0], a.Accounts[1])
	}
	if w.dump(everything_) != before || len(w.imports()) != 0 {
		t.Error("a look has changed something")
	}

	w.bring(bob, f)
	var u struct {
		Total sum
		Rows  []usageRow
	}
	for by, want := range map[string]string{"user": "bob 4,boss 1", "device": "DESKTOP-1 4,pc 1", "account": "Gemini API key 1,main 1,w***k@gmail.com 2,未知账号 1", "app": "未区分 1,终端 4"} {
		w.admn.ok("GET", "/api/usage?by="+by, "", &u)
		var got []string
		for _, r := range u.Rows {
			got = append(got, fmt.Sprint(strings.Replace(r.Name, "m***n@gmail.com", "main", 1), " ", r.Calls))
		}
		slices.Sort(got)
		if strings.Join(got, ",") != want {
			t.Errorf("by %s: %q", by, got)
		}
	}
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	if d := ds[1]; d.Name != "DESKTOP-1" || d.Active || d.Imported != w.now.Unix() || d.Account != "w***k@gmail.com" || d.Owner != "bob" || d.Version != "0.4.0" || d.Unknown != 3e6+1 {
		t.Errorf("%+v", d)
	}
	if x := w.imports(); len(x) != 1 || x[0] != (imported{1, 4, 1e7 + 4, "bob", "DESKTOP-1", 0}) {
		t.Errorf("%+v", x)
	}
	if code, text := w.send(w.admn, fmt.Sprint("owner=", bob), f); code != 400 || !strings.Contains(text, "没有新的用量") {
		t.Errorf("the same file again: %d %s", code, text)
	}
	if a = w.look("", f); a.Owner != bob || a.Fresh.Calls != 0 || a.Accounts[0].To == 0 || a.Known[0].ID != a.Accounts[0].To {
		t.Errorf("now everything is known: %+v", a)
	}

	w.now = w.now.Add(time.Hour)
	w.admn.ok("DELETE", "/api/admin/imports/1", "", nil)
	if got := w.dump(everything_); got != before {
		t.Errorf("something is left:\n%s\n%s", got, before)
	}
	if x := w.imports(); len(x) != 1 || x[0] != (imported{1, 4, 1e7 + 4, "bob", "DESKTOP-1", w.now.Unix()}) {
		t.Errorf("%+v", x)
	}
	if code, _ := w.admn.do("DELETE", "/api/admin/imports/1", ""); code != 404 {
		t.Error("taken back twice:", code)
	}
	w.bring(1, f) // the wrong one
	if a = w.look(fmt.Sprint("owner=", bob), f); a.Fresh.Calls != 4 || !slices.Equal(a.Others, []string{"boss"}) {
		t.Errorf("somebody else has it: %+v", a)
	}
	w.admn.ok("DELETE", "/api/admin/imports/2", "", nil)
	if a = w.look(fmt.Sprint("owner=", bob), f); len(a.Others) != 0 {
		t.Errorf("not any more: %+v", a)
	}
	w.bring(bob, f)
	if x := w.imports(); len(x) != 3 || x[0].Calls != 4 {
		t.Errorf("%+v", x)
	}
}

// A call counts once, whichever way it comes, and nothing is lost when a file is taken back.
func TestImportsOverlap(t *testing.T) {
	w := newWorld(t)
	d, at := w.device(0, "pc"), w.now.Add(-5*24*time.Hour)
	var c []api.Call
	for i := range 6 {
		c = append(c, w.used(i, at.Add(time.Duration(i)*time.Hour), "main", "gemini-4-neon", 1<<i))
	}
	report := func(calls ...api.Call) {
		t.Helper()
		var out []api.Call
		for _, x := range calls {
			out = append(out, w.reported(1, x))
		}
		if code, _ := d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: out}); code != 200 {
			t.Fatal(code)
		}
	}
	total := func(what string, want int64, imported ...int64) {
		t.Helper()
		var u struct{ Total sum }
		w.admn.ok("GET", "/api/usage?days=30", "", &u)
		var got []int64
		for _, x := range w.imports() {
			got = append(got, x.Calls)
		}
		slices.Reverse(got)
		if u.Total.Input != want || !slices.Equal(got, imported) {
			t.Errorf("%s: %06b, want %06b; from files %d, want %d", what, u.Total.Input, want, got, imported)
		}
	}
	report(c[0])
	w.bring(1, w.file("laptop", c[0], c[1], c[2]))
	total("the first was reported before", 0b111, 2)
	w.bring(1, w.file("laptop", c[1], c[2], c[3], c[4]))
	total("two of the second file are in the first", 0b11111, 2, 2)
	report(c[1], c[3])
	total("now reported as well", 0b11111, 1, 1)
	w.admn.ok("DELETE", "/api/admin/imports/1", "", nil)
	total("the second stands in for the first", 0b11111, 1, 2)
	w.admn.ok("DELETE", "/api/admin/imports/2", "", nil)
	total("only what was reported stays", 0b01011, 1, 2)
	w.bring(1, w.file("laptop", c...))
	total("everything again", 0b111111, 1, 2, 3)
	var u struct{ Rows []usageRow }
	w.admn.ok("GET", "/api/usage?by=account&days=30", "", &u)
	if len(u.Rows) != 1 || u.Rows[0].Name != "m***n@gmail.com" {
		t.Errorf("one account, whichever way it comes: %+v", u.Rows)
	}
}

// Whatever is reported, imported and taken back, in any order: what counts is what was reported and
// what is in the files that are left.
func TestImportsAtRandom(t *testing.T) {
	for seed := range uint64(12) {
		w := newWorld(t)
		_, bob := w.sub("bob", "")
		r, d := rand.New(rand.NewPCG(seed, 5)), map[int64]*dev{1: w.device(0, "pc"), bob: w.device(bob, "pc")}
		names, models := []string{"main", "work", "", api.AcctAPIKey}, []string{"gemini-4-neon", "claude-opus-5-5", "gemini-4-helium"}
		var all []api.Call
		for i := range 32 { // in a few slots, so that many share a row
			all = append(all, w.used(i, w.now.Add(-time.Duration(r.IntN(6))*4*time.Minute-24*time.Hour), names[r.IntN(4)], models[r.IntN(3)], 1<<i))
		}
		some := func() (out []int) {
			for i := range all {
				if r.IntN(4) == 0 {
					out = append(out, i)
				}
			}
			return
		}
		type file struct {
			id, user int64
			calls    []int
		}
		var files []file
		count := map[int64]int64{1: 0, bob: 0} // of what was reported, by user
		next := int64(1)
		for step := range 40 {
			user, what := []int64{1, bob}[r.IntN(2)], ""
			switch r.IntN(5) {
			case 0:
				what = "report"
				var rep api.Report
				for _, i := range some() {
					count[user] |= all[i].Input
					rep.Usage = append(rep.Usage, w.reported(user, all[i]))
				}
				rep.Accounts = []api.Account{acct("main", true), acct("work", false)}
				if code, _ := d[user].send(rep); code != 200 {
					t.Fatal(code)
				}
			case 1, 2:
				what = "import"
				f := file{next, user, some()}
				var calls []api.Call
				for _, i := range f.calls {
					calls = append(calls, all[i])
				}
				code, text := w.send(w.admn, fmt.Sprint("owner=", user), w.file([]string{"pc", "laptop"}[r.IntN(2)], calls...))
				if code == 200 {
					files, next = append(files, f), next+1
				} else if !strings.Contains(text, "没有新的用量") {
					t.Fatal(text)
				}
			case 3:
				if len(files) > 0 {
					what = "take back"
					i := r.IntN(len(files))
					w.admn.ok("DELETE", fmt.Sprint("/api/admin/imports/", files[i].id), "", nil)
					files = slices.Delete(files, i, i+1)
				}
			case 4:
				var ds []deviceView
				w.admn.ok("GET", "/api/devices", "", &ds)
				if x := ds[r.IntN(len(ds))]; len(x.Accounts) > 0 && x.Unknown > 0 {
					what = "assign"
					w.admn.ok("PUT", fmt.Sprint("/api/admin/devices/", x.ID), fmt.Sprintf(`{"unknown":%d}`, x.Accounts[0].ID), nil)
				}
			}
			for user, want := range count {
				for _, f := range files {
					if f.user == user {
						for _, i := range f.calls {
							want |= all[i].Input
						}
					}
				}
				var got, calls, fewest, marks int64
				w.s.db.QueryRow(`SELECT coalesce(sum(input),0),coalesce(sum(calls),0),coalesce(min(calls),1),(SELECT count(*) FROM seen WHERE user_id=?1) FROM usage WHERE device_id IN (SELECT id FROM devices WHERE user_id=?1)`, user).Scan(&got, &calls, &fewest, &marks)
				if got != want || calls != marks || fewest < 1 {
					t.Fatalf("seed %d, step %d, %s: user %d has %b, want %b; %d calls, %d ids, at least %d in a row", seed, step, what, user, got, want, calls, marks, fewest)
				}
			}
			if x := w.dump(`SELECT * FROM (SELECT i.device_id,c.t,c.account_id,c.model,c.app,sum(c.input) n FROM import_calls c JOIN imports i ON i.id=c.import_id WHERE c.counted=1 GROUP BY 1,2,3,4,5) x
				WHERE n>coalesce((SELECT sum(input) FROM usage u WHERE u.device_id=x.device_id AND u.t=x.t AND u.account_id=x.account_id AND u.model=x.model AND u.app=x.app),0)`); x != "" {
				t.Fatalf("seed %d, step %d, %s: on record, but not where the usage has it: %s", seed, step, what, x)
			}
		}
		for _, f := range files {
			w.admn.ok("DELETE", fmt.Sprint("/api/admin/imports/", f.id), "", nil)
		}
		if x := w.dump(`SELECT user_id,name FROM devices ORDER BY 1,2`); strings.Count(x, "pc") != 2 {
			t.Errorf("seed %d: %s", seed, x)
		}
		if n := w.dump(`SELECT count(*) FROM import_calls`); n != "0\n" {
			t.Errorf("seed %d: %s calls are still on record", seed, n)
		}
	}
}

func TestImportGoesWithTheDevice(t *testing.T) {
	w := newWorld(t)
	at := w.now.Add(-2 * 24 * time.Hour)
	f := w.file("ubuntu", w.used(1, at, "work", "gemini-4-neon", 10), w.used(2, at, "", "gemini-4-neon", 20))
	w.bring(1, f)
	var ds []deviceView
	devices := func(want ...string) {
		t.Helper()
		w.admn.ok("GET", "/api/devices", "", &ds)
		var got []string
		for _, d := range ds {
			got = append(got, d.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	}
	devices("ubuntu")
	w.admn.ok("PUT", fmt.Sprint("/api/admin/devices/", ds[0].ID), `{"name":"Office"}`, nil)
	w.bring(1, w.file("ubuntu", w.used(3, at, "work", "gemini-4-neon", 30)))
	devices("Office")

	// What nobody knew is given to an account, and that is taken back with the rest.
	w.admn.ok("PUT", fmt.Sprint("/api/admin/devices/", ds[0].ID), fmt.Sprintf(`{"unknown":%d}`, ds[0].Accounts[0].ID), nil)
	if x := w.dump(`SELECT account_id,calls,input FROM usage`); x != fmt.Sprintln(ds[0].Accounts[0].ID, 3, 60) {
		t.Error(x)
	}
	w.admn.ok("DELETE", "/api/admin/imports/1", "", nil)
	if x := w.dump(`SELECT account_id,calls,input FROM usage`); x != fmt.Sprintln(ds[0].Accounts[0].ID, 1, 30) {
		t.Error(x)
	}
	a := w.look("", w.file("ubuntu", w.used(2, at, "", "gemini-4-neon", 20)))
	if len(a.Accounts) != 1 || a.Accounts[0].To != ds[0].Accounts[0].ID {
		t.Errorf("goes where such usage of the device goes: %+v", a.Accounts[0])
	}

	// With the data of the device its files are gone, too, and can come again.
	w.admn.ok("DELETE", fmt.Sprint("/api/admin/devices/", ds[0].ID, "?data=1"), "", nil)
	devices()
	if x := w.imports(); len(x) != 2 || x[0].Undone == 0 || x[1].Undone == 0 {
		t.Errorf("%+v", x)
	}
	if x := w.dump(`SELECT (SELECT count(*) FROM seen),(SELECT count(*) FROM accounts),(SELECT count(*) FROM pools),(SELECT count(*) FROM import_calls)`); x != "0 0 0 0\n" {
		t.Error(x)
	}
	w.bring(1, f)

	// One day the device reports by itself. It goes on where the files have ended, with the same account.
	d := w.device(0, "ubuntu")
	devices("ubuntu")
	if !ds[0].Active {
		t.Errorf("%+v", ds[0])
	}
	work := func(n int, in int64) api.Call { return w.reported(1, w.used(n, at, "work", "gemini-4-neon", in)) }
	d.send(api.Report{Accounts: []api.Account{acct("work", true)}, Usage: []api.Call{work(1, 10), work(5, 50)}})
	if x := w.dump(`SELECT a.key,u.calls,u.input FROM usage u LEFT JOIN accounts a ON a.id=u.account_id ORDER BY 2`); x != fmt.Sprintln(nil, 1, 20)+fmt.Sprintln(key("work"), 2, 60) {
		t.Error(x)
	}
	w.admn.ok("DELETE", "/api/admin/imports/3", "", nil)
	if x := w.dump(`SELECT a.key,u.calls,u.input FROM usage u LEFT JOIN accounts a ON a.id=u.account_id ORDER BY 2`); x != fmt.Sprintln(key("work"), 2, 60) {
		t.Error("what it has reported itself stays:", x)
	}
	devices("ubuntu")
}

// Accounts can look the same once their addresses are masked.
func TestImportedAccounts(t *testing.T) {
	w := newWorld(t)
	at := w.now.Add(-24 * time.Hour)
	d := w.device(0, "pc")
	d.send(api.Report{Accounts: []api.Account{acct("main", true), acct("morgan", false)}, Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 1, 1), w.call(2, "morgan", "gemini-4-neon", 1, 1)}})
	f := w.file("laptop", w.used(3, at, "main", "gemini-4-neon", 1), w.used(4, at, "", "gemini-4-neon", 1))
	a := w.look("", f)
	if a.Owner != 1 || len(a.Known) != 2 || a.Accounts[0].To != 1 { // the only user there is, and the one signed in
		t.Errorf("%+v %+v", a, a.Accounts[0])
	}
	w.bring(1, f, "1:2", ":1")
	if x := w.dump(`SELECT account_id,calls FROM usage WHERE device_id=2 ORDER BY 1`); x != "1 1\n2 1\n" {
		t.Error("the administrator knows better:", x)
	}
	w.bring(1, w.file("laptop", w.used(5, at, "main", "gemini-4-neon", 1)), "1:0")
	w.bring(1, w.file("laptop", w.used(6, at, "main", "gemini-4-neon", 1)), "1:0")
	if x := w.dump(`SELECT count(*),count(DISTINCT key),count(DISTINCT pool_id) FROM accounts WHERE email='m***n@gmail.com'`); x != "4 4 4\n" {
		t.Error("two new ones:", x)
	}
	_, bob := w.sub("bob", "")
	if code, _ := w.send(w.admn, fmt.Sprintf("owner=%d&to=1:1", bob), f); code != 404 {
		t.Error("somebody else's account was accepted:", code)
	}
	// Two that look the same in one file are not one.
	g := w.file("tablet", w.used(7, at, "main", "gemini-4-neon", 1), w.used(8, at, "morgan", "gemini-4-neon", 1))
	w.bring(bob, g)
	if a = w.look(fmt.Sprint("owner=", bob), g); len(a.Known) != 2 || a.Accounts[0].To == a.Accounts[1].To || a.Accounts[1].To == 0 {
		t.Errorf("%+v %+v", a.Accounts[0], a.Accounts[1])
	}
	if a = w.look("", g); a.Owner != bob { // both have such accounts, but only one the device
		t.Errorf("%+v", a)
	}
}

// The quota that comes with a file tells when the weeks of the account began.
func TestImportedQuota(t *testing.T) {
	w := newWorld(t)
	_, bob := w.sub("bob", "")
	days := func(n float64) time.Time { return w.now.Add(time.Duration(n * 24 * float64(time.Hour))) }
	// The running week of Gemini began three days ago, and the one before with the first use, eleven days ago.
	f := w.file("laptop", w.used(1, days(-11), "work", "gemini-4-neon", 1e6), w.used(2, days(-5), "work", "gemini-4-neon", 1e6), w.used(3, days(-2), "work", "gemini-4-neon", 1e6))
	f.Quota = []api.Reading{{Acct: "1", Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: days(4).Unix(), At: w.now.Unix()}}
	before := w.dump(everything_)
	w.now = days(1)
	w.bring(bob, f)
	p := w.pools(w.admn, "").find(t, "w***k@gmail.com")
	if g := p.gauge("gemini-weekly"); g == nil || g.Remaining != .5 || g.At != f.MadeAt || !near(g.Members[0].USD, 3+15e-6) || g.Device != "laptop" {
		t.Errorf("%+v", p.Gauges)
	}
	var u struct {
		Total    sum
		Outside  []string
		From, To string
	}
	w.admn.ok("GET", "/api/usage?cycle=weekly&back=1", "", &u)
	if u.Total.Calls != 2 || len(u.Outside) != 0 {
		t.Errorf("the week before: %+v", u)
	}

	// A later file knows more. Once it is taken back, the first one counts again.
	g := w.file("laptop", w.used(4, days(-.5), "work", "gemini-4-neon", 1e6))
	g.Quota = []api.Reading{{Acct: "1", Bucket: "gemini-weekly", Window: "weekly", Remaining: .4, ResetAt: f.Quota[0].ResetAt, At: w.now.Unix()}}
	w.bring(bob, g)
	left := func() float64 { return w.pools(w.admn, "").find(t, "w***k@gmail.com").gauge("gemini-weekly").Remaining }
	if left() != .4 {
		t.Error(left())
	}
	w.admn.ok("DELETE", "/api/admin/imports/2", "", nil)
	if left() != .5 {
		t.Error(left())
	}
	w.admn.ok("DELETE", "/api/admin/imports/1", "", nil)
	if got := w.dump(everything_); got != before {
		t.Errorf("something is left:\n%s\n%s", got, before)
	}
}

func TestLargeImport(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	var rep api.Report
	for i := range 5000 {
		c := w.used(i, w.now.Add(-time.Duration(i+1)*10*time.Minute), "main", "gemini-4-neon", 10)
		if rep.Usage = append(rep.Usage, w.reported(1, c)); len(rep.Usage) == api.MaxBatch {
			rep.Accounts = []api.Account{acct("main", true)}
			d.send(rep)
			rep.Usage = nil
		}
	}
	var calls []api.Call
	for i := range 20000 {
		calls = append(calls, w.used(i, w.now.Add(-time.Duration(i+1)*3*time.Minute), "main", []string{"gemini-4-neon", "claude-opus-5-5"}[i%2], 10))
	}
	f, began := w.file("laptop", calls...), time.Now()
	if a := w.look("", f); a.Fresh.Calls != 15000 {
		t.Errorf("%+v", a)
	}
	looked := time.Since(began)
	w.bring(1, f)
	brought := time.Since(began) - looked
	w.admn.ok("DELETE", "/api/admin/imports/1", "", nil)
	t.Logf("20000 calls: %v to look, %v to import, %v to take back", looked, brought, time.Since(began)-looked-brought)
	if x := w.dump(`SELECT count(*),sum(calls),(SELECT count(*) FROM seen) FROM usage`); x != "5000 5000 5000\n" {
		t.Error(x)
	}
}

func TestImportRefuses(t *testing.T) {
	w := newWorld(t)
	bob, id := w.sub("bob", `,"scopes":{"own":{"usage":true},"all":{"usage":true,"quota":true,"accounts":true,"devices":true}}`)
	good := func() *offline.File { return w.file("pc", w.used(1, w.now.Add(-time.Hour), "main", "m", 5)) }
	for _, x := range [][2]string{{"GET", "/api/admin/imports"}, {"POST", "/api/admin/imports?owner=1"}, {"DELETE", "/api/admin/imports/1"}} {
		if code, _ := bob.do(x[0], x[1], ""); code != 403 {
			t.Errorf("%s %s by a sub-user: %d", x[0], x[1], code)
		}
		if code, _ := w.admn.do(x[0], x[1]+map[bool]string{true: "&", false: "?"}[strings.Contains(x[1], "?")]+fmt.Sprint("as=", id), ""); code != 403 {
			t.Errorf("%s %s while looking as one: %d", x[0], x[1], code)
		}
	}
	if code, _ := w.browser().do("GET", "/api/admin/imports", ""); code != 401 {
		t.Error("without signing in:", code)
	}
	for name, change := range map[string]func(f *offline.File){
		"negative":              func(f *offline.File) { f.Usage[0].Input = -1 },
		"too much":              func(f *offline.File) { f.Usage[0].Output = 1 << 40 },
		"outside of the time":   func(f *offline.File) { f.Usage[0].TS = f.To },
		"no id":                 func(f *offline.File) { f.Usage[0].ID = "" },
		"unknown account":       func(f *offline.File) { f.Usage[0].Acct = "7" },
		"unmasked":              func(f *offline.File) { f.Accounts[0].Email = "real.name@gmail.com" },
		"made in the future":    func(f *offline.File) { f.MadeAt += 3 * 86400 },
		"about the future":      func(f *offline.File) { f.To += 3 * 86400 },
		"the other way around":  func(f *offline.File) { f.From = f.To },
		"more thought than out": func(f *offline.File) { f.Usage[0].Thinking = 2 },
	} {
		f := good()
		change(f)
		if code, text := w.send(w.admn, "owner=1", f); code != 400 || !strings.Contains(text, "文件里") {
			t.Errorf("%s: %d %s", name, code, text)
		}
	}
	for body, want := range map[string]string{"": "不是", "hello": "不是", `{"format":"agy-meter","schema":1}`: "不完整"} {
		if code, text := w.admn.do("POST", "/api/admin/imports?owner=1", body); code != 400 || !strings.Contains(text, want) {
			t.Errorf("%q: %d %s", body, code, text)
		}
	}
	if code, text := w.send(w.admn, "", good()); code != 400 || !strings.Contains(text, "请选择用户") {
		t.Error("without an owner:", code, text)
	}
	if code, text := w.send(w.admn, "owner=99", good()); code != 400 || !strings.Contains(text, "用户不存在") {
		t.Error("an owner that is not there:", code, text)
	}
	if x := w.dump(`SELECT (SELECT count(*) FROM usage),(SELECT count(*) FROM devices),(SELECT count(*) FROM imports)`); x != "0 0 0\n" {
		t.Error(x)
	}
}
