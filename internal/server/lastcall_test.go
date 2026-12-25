package server

import (
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// lasts writes down when everybody on the quota page made their latest call, before now.
func (w *world) lasts(b *browser) string {
	w.t.Helper()
	var out []string
	for _, p := range w.pools(b, "").Pools {
		for _, q := range p.People {
			ago := "never"
			if q.Last != 0 {
				ago = w.now.Sub(time.Unix(q.Last, 0)).String()
			}
			out = append(out, strings.TrimSuffix(q.Name, "@gmail.com")+" "+ago)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func TestLastCall(t *testing.T) {
	w := newWorld(t)
	pc, nas := w.device(0, "pc"), w.device(0, "nas")
	n := 0
	call := func(account string, ago time.Duration) api.Call {
		n++
		c := w.call(n, account, "gemini-4-neon", 10, 0)
		c.TS = w.now.Add(-ago).Unix()
		return c
	}
	both := []api.Account{acct("main", true), acct("spare", true)}
	want := func(when, lasts string) {
		t.Helper()
		if got := w.lasts(w.admn); got != lasts {
			t.Errorf("%s: %q, want %q", when, got, lasts)
		}
	}
	pc.send(api.Report{Accounts: both})
	want("nothing yet", "m***n never, s***e never")
	old := call("main", 77*time.Second)
	pc.send(api.Report{Accounts: both, Usage: []api.Call{call("main", 3*time.Hour), old, call("main", 5*time.Minute), call("spare", 40*24*time.Hour)}})
	want("to the second, and however long ago", "m***n 1m17s, s***e 960h0m0s")
	nas.send(api.Report{Accounts: both[:1], Usage: []api.Call{call("main", 2*time.Hour)}}) // an old conversation comes late
	pc.send(api.Report{Accounts: both, Usage: []api.Call{call("main", time.Hour)}})
	want("not the one that came last", "m***n 1m17s, s***e 960h0m0s")
	nas.send(api.Report{Accounts: both[:1], Usage: []api.Call{call("main", 31*time.Second)}})
	want("on another device", "m***n 31s, s***e 960h0m0s")
	w.now = w.now.Add(time.Minute)
	again := old
	again.Acct = key("spare")
	pc.send(api.Report{Accounts: both, Usage: []api.Call{old}})   // the answer was lost
	pc.send(api.Report{Accounts: both, Usage: []api.Call{again}}) // it stays where it was counted
	want("repeated", "m***n 1m31s, s***e 960h1m0s")

	// Clocks that are off do not make up calls to come.
	pc.send(api.Report{SentAt: w.now.Add(time.Hour).Unix(), Accounts: both, Usage: []api.Call{call("spare", 20*time.Second-time.Hour)}})
	want("an hour fast", "m***n 1m31s, s***e 20s")
	pc.send(api.Report{Accounts: both, Usage: []api.Call{call("spare", -20*time.Second)}})
	want("a little fast", "m***n 1m31s, s***e 0s")

	// A call can find its account later.
	w.now = w.now.Add(time.Minute)
	late := call("", 9*time.Second)
	nas.send(api.Report{Accounts: both[:1], Usage: []api.Call{late}})
	want("whose is it?", "m***n 2m31s, s***e 1m0s")
	late.Acct = key("main")
	nas.send(api.Report{Accounts: both[:1], Usage: []api.Call{late}})
	want("it is known now", "m***n 9s, s***e 1m0s")
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	give := func(device deviceView, name string) {
		i := slices.IndexFunc(device.Accounts, func(a choice) bool { return a.Name == name+"@gmail.com" })
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", device.ID), fmt.Sprintf(`{"unknown":%d}`, device.Accounts[i].ID), nil)
	}
	w.now = w.now.Add(20 * time.Minute) // 20:22
	nas.send(api.Report{Usage: []api.Call{call("", 20*24*time.Hour)}})
	give(ds[1], "s***e") // which has nothing to do with the call that was not known at first
	want("old history", "m***n 20m9s, s***e 21m0s")
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[1].ID), `{"unknown":0}`, nil)
	nas.send(api.Report{Usage: []api.Call{call("", 4*time.Second), call("", 6*time.Minute)}})
	want("not known", "m***n 20m9s, s***e 21m0s")
	var left int
	if w.s.db.QueryRow(`SELECT count(*) FROM last_call WHERE account_id<=0`).Scan(&left); left != 0 {
		t.Error("calls of nobody:", left)
	}
	give(ds[1], "m***n")
	want("given to an account by hand, to five minutes", "m***n 2m0s, s***e 21m0s")

	// It goes with the statistics.
	w.admn.ok("DELETE", fmt.Sprintf("/api/admin/devices/%d", ds[1].ID), "", nil)
	want("switched off", "m***n 2m0s, s***e 21m0s")
	w.admn.ok("DELETE", fmt.Sprintf("/api/admin/devices/%d?data=1", ds[1].ID), "", nil)
	want("deleted", "m***n 23m17s, s***e 21m0s")
	if w.s.db.QueryRow(`SELECT count(*) FROM last_call WHERE device_id=?`, ds[1].ID).Scan(&left); left != 0 {
		t.Error("left over:", left)
	}
}

// Up to 0.2.5 only the five minutes were kept in which something was used.
func TestLastCallOfOlderVersions(t *testing.T) {
	dir := t.TempDir()
	open := func() *Server {
		s, err := Open(Config{Data: dir, Log: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	last := func(s *Server) (out string) {
		s.db.QueryRow(`SELECT group_concat(device_id||'/'||account_id||'='||at,' ') FROM last_call`).Scan(&out)
		return
	}
	s := open()
	if _, err := s.db.Exec(`INSERT INTO users(username,group_id,salt,created_at) VALUES('boss',1,x'00',0);
		INSERT INTO devices(user_id,name,os,arch,created_at) VALUES(1,'pc','linux','amd64',0),(1,'nas','linux','amd64',0);
		INSERT INTO usage VALUES(300,1,7,'m',0,2,1,1,1,1,1,1),(900,1,7,'m',0,2,1,1,1,1,1,1),(600,1,7,'n',0,2,1,1,1,1,1,1),(600,1,0,'m',0,2,1,1,1,1,1,1),(300,2,7,'m',0,2,1,1,1,1,1,1);
		INSERT INTO usage VALUES(4102444800,2,7,'m',0,2,1,1,1,1,1,1);
		DROP TABLE last_call`); err != nil { // the clock of the second device was off for a while
		t.Fatal(err)
	}
	s.Close()
	s = open()
	if got := last(s); got != "1/7=900 2/7=300" {
		t.Error(got)
	}
	// An older version was used in between.
	s.db.Exec(`UPDATE last_call SET at=1111 WHERE device_id=1 AND account_id=7; INSERT INTO usage VALUES(1200,2,7,'m',0,2,1,1,1,1,1,1)`)
	s.Close()
	s = open()
	defer s.Close()
	if got := last(s); got != "1/7=1111 2/7=1200" {
		t.Error(got)
	}
}
