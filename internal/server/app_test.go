package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

type split struct {
	Name, Account, Device, App string
	Calls, Input               int64
	Parts                      []split
}

func (w *world) usage(b *browser, query string) (rows map[string]split, total int64) {
	w.t.Helper()
	var u struct {
		Total sum
		Rows  []split
	}
	b.ok("GET", "/api/usage?"+query, "", &u)
	rows = map[string]split{}
	for _, r := range u.Rows {
		rows[r.Name] = r
	}
	return rows, u.Total.Input
}

func (r split) parts() string {
	var out []string
	for _, p := range r.Parts {
		out = append(out, fmt.Sprintf("%s|%s|%s=%d", p.Account, p.Device, p.App, p.Input))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// One account on one device, used in different programs.
func TestUsageByProgram(t *testing.T) {
	w := newWorld(t)
	pc, vps := w.device(0, "pc"), w.device(0, "vps")
	n := 0
	call := func(app string, in int64) api.Call {
		n++
		c := w.call(n, "main", "gemini-4-neon", in, 0)
		c.App = app
		return c
	}
	pc.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{call("cli", 1), call("app", 20), call("t3", 300), call("t3", 4000), call("something new", 50000)}})
	vps.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{call("t3", 600000)}})

	rows, total := w.usage(w.admn, "by=app")
	if len(rows) != 4 || rows["终端"].Input != 1 || rows["App / IDE"].Input != 20 || rows["T3 Code"].Input != 604300 || rows["未区分"].Input != 50000 || total != 654321 {
		t.Errorf("%+v %d", rows, total)
	}
	if got := rows["T3 Code"].parts(); got != "m***n@gmail.com|pc|=4300 m***n@gmail.com|vps|=600000" {
		t.Error(got)
	}
	rows, _ = w.usage(w.admn, "by=account")
	if got := rows["m***n@gmail.com"].parts(); got != "|pc|App / IDE=20 |pc|T3 Code=4300 |pc|未区分=50000 |pc|终端=1 |vps|T3 Code=600000" {
		t.Error(got)
	}
	rows, _ = w.usage(w.admn, "by=device")
	if got := rows["pc"].parts(); got != "m***n@gmail.com||App / IDE=20 m***n@gmail.com||T3 Code=4300 m***n@gmail.com||未区分=50000 m***n@gmail.com||终端=1" {
		t.Error(got)
	}

	// The split must not tell what somebody may not see.
	for all, want := range map[string]string{"u": "", "ud": "|pc|=4300 |vps|=600000", "ua": "m***n@gmail.com||=604300"} {
		b, _ := w.sub("eve"+all, ","+see("all="+all))
		rows, total := w.usage(b, "by=app")
		if got := rows["T3 Code"].parts(); got != want || total != 654321 {
			t.Errorf("%s: %q, want %q", all, got, want)
		}
	}
}

// Clients up to 0.2.0 did not say which program made a call. After the update they send
// what is still on the device once more.
func TestHistoryIsSortedByProgram(t *testing.T) {
	w := newWorld(t)
	d, other := w.device(0, "pc"), w.device(0, "copy")
	var old []api.Call
	for i := range 6 {
		c := w.call(i+1, "main", "gemini-4-neon", int64(100+i), 7) // all in one slot
		if i == 4 {
			c.Acct = "" // from before the first sign-in
		}
		if i == 5 {
			c.Input = 150_000 // priced differently
		}
		old = append(old, c)
	}
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: old})
	sum := func(query string) string {
		rows, total := w.usage(w.admn, query)
		var out []string
		for name, r := range rows {
			out = append(out, fmt.Sprintf("%s:%d/%d", name, r.Calls, r.Input))
		}
		slices.Sort(out)
		return fmt.Sprint(total, out)
	}
	if got := sum("by=app"); got != "150510 [未区分:6/150510]" {
		t.Fatal(got)
	}
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	account := ds[0].Accounts[0].ID
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), fmt.Sprintf(`{"unknown":%d}`, account), nil)

	again := slices.Clone(old)
	for i := range again {
		again[i].App = []string{"cli", "t3", "t3", "app", "app", "cli"}[i]
	}
	other.send(api.Report{Usage: again[:1]}) // has the same conversation, but did not report it
	if got := sum("by=app"); got != "150510 [未区分:6/150510]" {
		t.Error("another device moved it:", got)
	}
	want := "150510 [App / IDE:2/207 T3 Code:2/203 终端:2/150100]"
	w.now = w.now.Add(3 * time.Hour)
	d.send(api.Report{SentAt: w.now.Unix() - 200, Usage: again}) // its clock now seems to be 200 s slow
	if got := sum("by=app"); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	for range 2 { // an answer may get lost, so that the same report comes again
		d.send(api.Report{Usage: again})
	}
	if got := sum("by=app"); got != want {
		t.Error("sending it again changed something:", got)
	}
	if got := sum("by=account"); got != "150510 [m***n@gmail.com:6/150510]" {
		t.Error("the account given by hand is lost:", got)
	}
	var rows, zero int
	w.s.db.QueryRow(`SELECT count(*), sum(calls=0) FROM usage`).Scan(&rows, &zero)
	if rows != 4 || zero != 0 {
		t.Errorf("%d rows, %d of them empty", rows, zero)
	}
}

func TestDatabaseOfTheFirstVersions(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "agy-meter.db")))
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := strings.Cut(schema, "CREATE TABLE IF NOT EXISTS usage(")
	before = strings.Replace(before, "scopes TEXT NOT NULL DEFAULT '{}'", `scope TEXT NOT NULL DEFAULT 'own' CHECK(scope IN ('own','group','groups','all')), scope_groups TEXT NOT NULL DEFAULT '[]',
  see_usage INTEGER NOT NULL DEFAULT 1, see_quota INTEGER NOT NULL DEFAULT 1, see_accounts INTEGER NOT NULL DEFAULT 0, see_devices INTEGER NOT NULL DEFAULT 1`, 1)
	_, after, _ := strings.Cut(schema, "PRIMARY KEY(user_id, id)) WITHOUT ROWID;\n")
	if _, err := db.Exec(before + `
CREATE TABLE IF NOT EXISTS usage(t INTEGER NOT NULL, device_id INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE, account_id INTEGER NOT NULL,
  model TEXT NOT NULL, tier INTEGER NOT NULL, calls INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
  output INTEGER NOT NULL, thinking INTEGER NOT NULL, PRIMARY KEY(t, device_id, account_id, model, tier)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_device ON usage(device_id);
CREATE TABLE IF NOT EXISTS seen(user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, id BLOB NOT NULL, PRIMARY KEY(user_id, id)) WITHOUT ROWID;
` + after + `
INSERT INTO groups(name) VALUES('g');
INSERT INTO groups(name) VALUES('h');
INSERT INTO users(username,admin,group_id,salt,created_at) VALUES('boss',1,1,x'00',0);
INSERT INTO users(username,group_id,salt,created_at,scope,scope_groups,see_usage,see_quota,see_accounts,see_devices) VALUES
  ('own',1,x'00',0,'own','[]',1,1,0,1), ('group',2,x'00',0,'group','[]',1,1,1,1), ('groups',2,x'00',0,'groups','[1,2]',1,0,0,1),
  ('other',2,x'00',0,'groups','[1]',0,1,1,0), ('nobody',2,x'00',0,'groups','[]',1,1,1,1), ('all',1,x'00',0,'all','[]',1,0,0,0);
INSERT INTO devices(user_id,name,os,arch,created_at) VALUES(1,'pc','linux','amd64',0);
INSERT INTO usage VALUES(300,1,0,'m',0,2,30,4,5,60,7),(600,1,0,'m',0,1,1,1,1,1,1);
INSERT INTO seen VALUES(1,x'01');
INSERT INTO settings VALUES('quota_poll','false');
PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 { // the second start finds it upgraded
		s, err := Open(Config{Data: dir, Log: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		var version, rows, input, thinking, app, seen, fk int
		s.db.QueryRow(`PRAGMA user_version`).Scan(&version)
		s.db.QueryRow(`SELECT count(*),sum(input),sum(thinking),max(app) FROM usage`).Scan(&rows, &input, &thinking, &app)
		s.db.QueryRow(`SELECT count(*) FROM seen WHERE app=0`).Scan(&seen)
		s.db.QueryRow(`SELECT count(*) FROM pragma_index_list('usage') WHERE name='usage_device'`).Scan(&fk)
		if version != len(migrations)+1 || rows != 2 || input != 31 || thinking != 8 || app != 0 || seen != 1 || fk != 1 {
			t.Error(version, rows, input, thinking, app, seen, fk)
		}
		if p, err := s.pace(context.Background()); err != nil || p != (pace{0, queryOff, 60}) {
			t.Errorf("quota queries were switched off: %+v %v", p, err)
		}
		for id, want := range map[int64]string{2: "own=uqd", 3: "own=uqad group=uqad", 4: "own=ud group=ud 1=ud", 5: "own=qa 1=qa", 6: "own=uqad", 7: "own=u all=u"} {
			v, err := s.viewer(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := json.Marshal(v.Scopes); `"scopes":`+string(b) != see(want) || v.Limit != 3 || !v.Active {
				t.Errorf("%s: %s, want %s", v.Name, b, see(want))
			}
		}
		if v, err := s.viewer(context.Background(), 1); err != nil || !v.may(everything) || !v.Admin {
			t.Errorf("%+v %v", v, err)
		}
		s.Close()
	}
}

func TestCustomDates(t *testing.T) {
	w := newWorld(t) // 20:00 in Shanghai
	d := w.device(0, "pc")
	at := func(n int, day string, in int64) api.Call {
		c := w.call(n, "main", "gemini-4-neon", in, 0)
		x, _ := time.ParseInLocation("2006-01-02 15:04", day, time.FixedZone("", 8*3600))
		c.TS = x.Unix()
		return c
	}
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{
		at(1, "2024-02-28 23:59", 1), at(2, "2024-02-29 00:01", 20), at(3, "2024-03-01 23:59", 300), at(4, "2024-03-02 00:00", 4000), at(5, "2026-12-23 08:00", 50000)}})
	var u struct {
		From, To, Today string
		Total           sum
		Daily           []timeRow
	}
	for q, want := range map[string]string{
		"from=2024-02-29&to=2024-03-01": "2024-02-29 2024-03-01 320 2",
		"from=2024-02-29&to=2024-02-29": "2024-02-29 2024-02-29 20 24",      // hours
		"from=2024-02-01&to=2026-12-31": "2024-02-01 2026-12-31 54321 1057", // the days to come stay out of the chart
		"from=2023-09-01&to=2023-10-23": "2023-09-01 2023-10-23 0 53",       // before the first usage
		"from=2027-01-01&to=2027-01-31": "2027-01-01 2027-01-31 0 0",
		"days=1":                        "2026-12-23 2026-12-23 50000 24",
		"days=2":                        "2026-12-22 2026-12-23 50000 7",
		"days=30":                       "2026-11-24 2026-12-23 50000 30",
		"days=0":                        "2026-12-17 2026-12-23 50000 7",
	} {
		w.admn.ok("GET", "/api/usage?"+q, "", &u)
		if got := fmt.Sprint(u.From, " ", u.To, " ", u.Total.Input, " ", len(u.Daily)); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
		var sum int64
		for _, d := range u.Daily {
			sum += d.Tokens["gemini-4-neon"]
		}
		if sum != u.Total.Input || u.Today != "2026-12-23" {
			t.Errorf("%s: %d in the chart, %+v", q, sum, u)
		}
	}
	for _, q := range []string{"from=2024-03-01&to=2024-02-01", "from=2024-03-01", "from=x&to=y", "from=1999-01-01&to=2026-01-01"} {
		if code, _ := w.admn.do("GET", "/api/usage?"+q, ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
}

// A device may learn only later who made some calls. It sends them again then.
func TestCallsWhoseAccountIsKnownLater(t *testing.T) {
	w := newWorld(t)
	d, other := w.device(0, "pc"), w.device(0, "copy")
	main := []api.Account{acct("main", true)}
	var calls []api.Call
	for i := range 5 {
		c := w.call(i+1, "", "gemini-4-neon", int64(100+i), 7) // all in one slot
		c.App = []string{"t3", "t3", "t3", "app", ""}[i]
		calls = append(calls, c)
	}
	own := w.call(6, "main", "gemini-4-neon", 1000, 0)
	own.App = "t3"
	d.send(api.Report{Accounts: main, Usage: append(slices.Clone(calls), own)})
	sum := func(by string) string {
		rows, total := w.usage(w.admn, "by="+by)
		var out []string
		for name, r := range rows {
			out = append(out, fmt.Sprintf("%s:%d/%d", name, r.Calls, r.Input))
		}
		slices.Sort(out)
		return fmt.Sprint(total, out)
	}
	if got := sum("account"); got != "1510 [m***n@gmail.com:1/1000 未知账号:5/510]" {
		t.Fatal(got)
	}
	named := slices.Clone(calls)
	for i := range named {
		named[i].Acct = key("main")
	}
	named[4].App = "cli"
	named[0].App = "vs" // the program that was told first stays

	other.send(api.Report{Accounts: main, Usage: named[:1]}) // has the same conversation, but did not report it
	d.send(api.Report{Usage: calls})                         // nobody knows more yet
	d.send(api.Report{Usage: named[:1]})                     // names an account that the report does not describe
	if got := sum("account"); got != "1510 [m***n@gmail.com:1/1000 未知账号:5/510]" {
		t.Error("moved without a reason:", got)
	}
	w.now = w.now.Add(3 * time.Hour)
	for range 3 { // an answer may get lost, so that the same report comes again
		d.send(api.Report{SentAt: w.now.Unix() - 200, Accounts: main, Usage: named[1:2]}) // its clock now seems to be 200 s slow
		if got := sum("account"); got != "1510 [m***n@gmail.com:2/1101 未知账号:4/409]" {
			t.Fatal(got)
		}
	}
	half := calls[4]
	half.App = "cli" // the program is known first
	d.send(api.Report{Usage: []api.Call{half}})
	if got, by := sum("account"), sum("app"); got != "1510 [m***n@gmail.com:2/1101 未知账号:4/409]" || by != "1510 [App / IDE:1/103 T3 Code:4/1303 终端:1/104]" {
		t.Error(got, by)
	}
	d.send(api.Report{Accounts: main, Usage: append(slices.Clone(named), own)})
	if got, by := sum("account"), sum("app"); got != "1510 [m***n@gmail.com:6/1510]" || by != "1510 [App / IDE:1/103 T3 Code:4/1303 终端:1/104]" {
		t.Error(got, by)
	}
	d.send(api.Report{Accounts: main, Usage: calls}) // an old report that comes late takes nothing back
	if got := sum("account"); got != "1510 [m***n@gmail.com:6/1510]" {
		t.Error(got)
	}
	var rows, zero int
	w.s.db.QueryRow(`SELECT count(*), sum(calls=0) FROM usage`).Scan(&rows, &zero)
	if rows != 3 || zero != 0 {
		t.Errorf("%d rows, %d of them empty", rows, zero)
	}
}

// What an administrator has decided about unknown usage stays.
func TestAssignedCallsStay(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	both := []api.Account{acct("main", true), acct("spare", true)}
	first, later, old := w.call(1, "", "gemini-4-neon", 1, 0), w.call(2, "", "gemini-4-neon", 20, 0), w.call(3, "", "gemini-4-neon", 300, 0)
	d.send(api.Report{Accounts: both, Usage: []api.Call{first}})
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	i := slices.IndexFunc(ds[0].Accounts, func(a choice) bool { return a.Name == "s***e@gmail.com" })
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), fmt.Sprintf(`{"unknown":%d}`, ds[0].Accounts[i].ID), nil)
	d.send(api.Report{Usage: []api.Call{later}}) // follows that decision
	first.Acct, later.Acct = key("main"), key("main")
	d.send(api.Report{Accounts: both, Usage: []api.Call{first, later}})
	rows, _ := w.usage(w.admn, "by=account")
	if len(rows) != 1 || rows["s***e@gmail.com"].Input != 21 {
		t.Errorf("%+v", rows)
	}
	// Up to 0.2.4 the server did not remember which calls had no account.
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), `{"unknown":0}`, nil)
	d.send(api.Report{Usage: []api.Call{old}})
	w.s.db.Exec(`UPDATE seen SET app=0 WHERE id=?`, []byte{15: 3})
	old.Acct = key("main")
	d.send(api.Report{Accounts: both, Usage: []api.Call{old}})
	if rows, _ := w.usage(w.admn, "by=account"); rows["未知账号"].Input != 300 {
		t.Errorf("%+v", rows)
	}
}

// Agy explains some failures at length, and what matters may come last.
func TestLongProblems(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	problem := "无法识别终端里登录的账号：" + strings.Repeat("x", 900) + "\n无法识别T3 Code里登录的账号：actively refused it."
	d.send(api.Report{Problem: problem})
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	if ds[0].Problem != problem {
		t.Errorf("%q", ds[0].Problem)
	}
}
