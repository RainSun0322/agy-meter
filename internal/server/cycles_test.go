package server

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

type cyclePage struct {
	Bar, From, To string
	Total         sum
	Rows          []usageRow
	Daily         []timeRow
	Cycles        []cycle
	Outside       []string
}

func (w *world) cycle(b *browser, query string) (u cyclePage) {
	w.t.Helper()
	b.ok("GET", "/api/usage?"+query, "", &u)
	return
}

// bars writes down the columns that are not empty, in millions of tokens, after the number of all.
func (u cyclePage) bars() string {
	out := []string{fmt.Sprint(len(u.Daily))}
	for _, d := range u.Daily {
		n := int64(0)
		for _, x := range d.Tokens {
			n += x
		}
		if n > 0 {
			out = append(out, strings.TrimSpace(d.Day[8:]+" "+d.Hour)+"="+fmt.Sprint(n/1e6))
		}
	}
	return strings.Join(out, " ")
}

// What began a window counts until its last minute.
func TestCyclesAboutToEnd(t *testing.T) {
	for _, window := range []string{"5h", "weekly"} {
		w := newWorld(t)
		began := time.Date(2026, 12, 23, 7, 4, 0, 0, time.UTC)
		end := began.Add(windowLength(window))
		w.now = end.Add(-10 * time.Second)
		first := w.call(1, "main", "gemini-4-neon", 1e6, 0)
		first.TS = began.Unix()
		w.device(0, "pc").send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{first}, Quota: []api.Reading{
			{Acct: key("main"), Bucket: "gemini-" + window, Window: window, Remaining: .5, ResetAt: end.Unix(), At: w.now.Unix()}}})
		if got, want := w.cycle(w.admn, "cycle="+window).Total.Weighted, w.pools(w.admn, "").Pools[0].gauge("gemini-" + window).Members[0].USD; got != want || want == 0 {
			t.Errorf("%s: %v, but %v on the quota page", window, got, want)
		}
	}
}

// Every pool has windows of its own, and the two families have separate ones.
func TestRunningCycles(t *testing.T) {
	w := newWorld(t) // 20:00 on the 23rd in Shanghai
	pc, vps := w.device(0, "pc"), w.device(0, "vps")
	n := 0
	call := func(account, model string, ago time.Duration, millions int64) api.Call {
		n++
		c := w.call(n, account, model, millions*1e6, 0)
		c.TS = w.now.Add(-ago).Unix()
		return c
	}
	reading := func(account, bucket, window string, left float64, in time.Duration) api.Reading {
		r := api.Reading{Acct: key(account), Bucket: bucket, Window: window, Remaining: left, ResetAt: w.now.Add(in).Unix(), At: w.now.Unix()}
		if left == 1 {
			r.ResetAt = 0
		}
		return r
	}
	const neon, opus = "gemini-4-neon", "claude-opus-5-5"
	const h, d = time.Hour, 24 * time.Hour
	pc.send(api.Report{Accounts: []api.Account{acct("main", true), acct("spare", true)}, Quota: []api.Reading{
		reading("main", "gemini-5h", "5h", .5, 2*h-7*time.Minute), reading("main", "gemini-weekly", "weekly", .5, 3*d), // began 3:07 and 4 days ago
		reading("main", "3p-5h", "5h", .5, 4*h), reading("main", "3p-weekly", "weekly", .5, 6*d), // 1 hour and 1 day ago
		reading("spare", "gemini-5h", "5h", 1, 0), reading("spare", "gemini-weekly", "weekly", .9, 6*d+12*h), // not at all, and 12 hours ago
	}, Usage: []api.Call{
		call("main", neon, 10*time.Minute, 1), call("main", neon, 3*h+7*time.Minute, 2), call("main", neon, 3*h+11*time.Minute, 4), call("main", neon, 4*d-time.Minute, 8), call("main", neon, 4*d+6*time.Minute, 16),
		call("main", opus, 50*time.Minute, 32), call("main", opus, 70*time.Minute, 64), call("main", opus, 25*h, 128),
		call("spare", neon, h, 256), call("spare", neon, 13*h, 512), call("spare", opus, h, 1024), // nothing is known about its other quota
	}})
	vps.send(api.Report{Usage: []api.Call{call("", neon, h, 2048), func() api.Call { c := call("", neon, h, 4096); c.Acct = api.AcctAPIKey; return c }()}})

	spare := ""
	for _, r := range w.cycle(w.admn, "by=account&days=7").Rows {
		if r.Name[:1] == "s" {
			spare = r.Key
		}
	}
	for _, x := range []struct{ query, sums, bars, cycles, outside string }{
		{"cycle=5h&by=account", "m=35", "14 23 16:45=2 23 19:00=32 23 19:45=1", "m gemini 12/23 16:53 - 12/23 21:53, m 3p 12/23 19:00 - 12/24 00:00", "Gemini API key, s***e@gmail.com, 未知账号"}, // the slot of 16:50 belongs to it
		{"cycle=5h&by=model&model=" + opus, "C=32", "5 23 19:00=32", "m 3p 12/23 19:00 - 12/24 00:00", "s***e@gmail.com"},
		{"cycle=5h&by=model&model=" + neon, "G=3", "14 23 16:45=2 23 19:45=1", "m gemini 12/23 16:53 - 12/23 21:53", "Gemini API key, 未知账号"},
		{"cycle=weekly&by=account", "s=256 m=111", "5 19=8 23=359", "m gemini 12/19 20:00 - 12/26 20:00, m 3p 12/22 20:00 - 12/29 20:00, s gemini 12/23 08:00 - 12/30 08:00", "Gemini API key, s***e@gmail.com, 未知账号"},
		{"cycle=weekly&by=model", "G=271 C=96", "5 19=8 23=359", "m gemini 12/19 20:00 - 12/26 20:00, m 3p 12/22 20:00 - 12/29 20:00, s gemini 12/23 08:00 - 12/30 08:00", "Gemini API key, s***e@gmail.com, 未知账号"},
		{"cycle=weekly&by=model&model=" + opus, "C=96", "2 23=96", "m 3p 12/22 20:00 - 12/29 20:00", "s***e@gmail.com"},
		{"cycle=weekly&by=model&model=" + neon + "&account=" + spare, "G=256", "24 23 19:00=256", "s gemini 12/23 08:00 - 12/30 08:00", ""}, // it began today
		{"cycle=5h&by=model&account=" + spare, "", "1", "", "s***e@gmail.com"},
	} {
		u := w.cycle(w.admn, x.query)
		var sums, cs []string
		total := int64(0)
		for _, r := range u.Rows {
			sums = append(sums, fmt.Sprintf("%s=%d", r.Name[:1], r.Input/1e6))
			total += r.Input
		}
		for _, c := range u.Cycles {
			cs = append(cs, fmt.Sprintf("%s %s %s - %s", c.Pool[:1], c.Family, c.From, c.To))
		}
		slices.Sort(sums)
		want := strings.Fields(x.sums)
		slices.Sort(want)
		if !slices.Equal(sums, want) || u.Total.Input != total {
			t.Errorf("%s: %v (%d), want %v", x.query, sums, u.Total.Input/1e6, want)
		}
		if got := u.bars(); got != x.bars {
			t.Errorf("%s: bars %q, want %q", x.query, got, x.bars)
		}
		if got := strings.Join(cs, ", "); got != x.cycles {
			t.Errorf("%s: cycles %q, want %q", x.query, got, x.cycles)
		}
		if got := strings.Join(u.Outside, ", "); got != x.outside {
			t.Errorf("%s: without %q, want %q", x.query, got, x.outside)
		}
	}
	// A row that is open has the same columns.
	u := w.cycle(w.admn, "cycle=weekly&by=account&open="+spare)
	for _, r := range u.Rows {
		if r.Key == spare && (len(r.Daily) != 5 || r.Daily[4].Tokens[neon] != 256e6) {
			t.Errorf("%+v", r.Daily)
		}
	}
	if u.Bar != "day" || u.From != "2026-12-19" || u.To != "2026-12-23" {
		t.Errorf("%s %s %s", u.Bar, u.From, u.To)
	}
	evening := w.now
	w.now = time.Date(2026, 12, 23, 15, 58, 0, 0, time.UTC) // 23:58
	if u := w.cycle(w.admn, "cycle=weekly"); u.To != "2026-12-23" || u.Total.Input != 367e6 {
		t.Errorf("%s, %d", u.To, u.Total.Input)
	}
	w.now = evening

	// Windows that are over do not count any more. What is used after that belongs to the next.
	w.now = w.now.Add(150 * time.Minute) // 22:30
	if u := w.cycle(w.admn, "cycle=5h"); u.Total.Input != 32e6 || len(u.Cycles) != 1 {
		t.Errorf("%+v", u)
	}
	pc.send(api.Report{Accounts: []api.Account{acct("main", true), acct("spare", true)}, Usage: []api.Call{call("main", neon, 10*time.Minute, 5), call("spare", neon, 20*time.Minute, 7)}})
	if u := w.cycle(w.admn, "cycle=5h&by=account"); u.Total.Input != 44e6 || len(u.Cycles) != 3 || fmt.Sprint(u.Cycles[1]) != fmt.Sprint(cycle{Pool: "m***n@gmail.com", Family: "gemini", From: "12/23 21:53"}) {
		t.Errorf("%+v", u)
	}
	w.now = w.now.Add(150 * time.Minute) // 01:00, and spare may have had two windows since 20:00
	if u := w.cycle(w.admn, "cycle=5h&by=account"); u.Total.Input != 5e6 || len(u.Cycles) != 1 || fmt.Sprint(u.Outside) != "[s***e@gmail.com]" {
		t.Errorf("%+v", u)
	}
	w.now = w.now.Add(5 * time.Hour)
	if u := w.cycle(w.admn, "cycle=5h"); u.Total.Calls != 0 || len(u.Cycles) != 0 || len(u.Rows) != 0 || u.bars() != "1" || len(u.Outside) != 0 {
		t.Errorf("%+v", u)
	}
	if code, _ := w.admn.do("GET", "/api/usage?cycle=daily", ""); code != 400 {
		t.Error("an unknown cycle:", code)
	}
}

// What is summed up for the running windows is what the quota page shows, for everybody.
func TestCyclesMatchTheQuotaPage(t *testing.T) {
	models := []string{"gemini-4-neon", "gemini-4-neon-c", "gemini-3-8-flash", "claude-opus-5-5", "claude-sonnet-5-5", "gemini-pro-orchestrator-neon"}
	for seed := range uint64(12) {
		r := rand.New(rand.NewPCG(seed, 7))
		w := newWorld(t)
		w.now = time.Unix(newYear2027+int64(r.IntN(5*86400)), 0) // the price of Flash changes at the turn of the year
		w.admn.ok("PUT", "/api/admin/settings", `{"timezone":"`+[]string{"Asia/Kathmandu", "Europe/Berlin", "America/New_York"}[seed%3]+`","quota_factor":{"claude-opus-5-5":1.5,"gemini-4-neon":0.5}}`, nil)
		bob, id := w.sub("bob", ","+see([]string{"own=uqad", "own=uq all=u", "own=uqad family=uq", "own=uqad group=uqd"}[seed%4]))
		devs := []*dev{w.device(0, "pc"), w.device(0, "nas"), w.device(id, "vps")}
		n := 0
		for i, names := range [][]string{{"a1", "a2"}, {"a2", "a3"}, {"b1", "b2"}} {
			rep := api.Report{}
			for _, name := range names {
				rep.Accounts = append(rep.Accounts, api.Account{Key: key(name), Email: name + "***@gmail.com", Current: true})
				for _, b := range []string{"gemini-5h", "gemini-weekly", "3p-5h", "3p-weekly"} {
					_, window, _ := strings.Cut(b, "-")
					if r.IntN(6) > 0 {
						rep.Quota = append(rep.Quota, api.Reading{Acct: key(name), Bucket: b, Window: window, Remaining: r.Float64(), ResetAt: w.now.Unix() + r.Int64N(int64(windowLength(window)/time.Second)), At: w.now.Unix() - 60})
					}
				}
				for range 60 {
					n++
					c := w.call(n, name, models[r.IntN(len(models))], int64(r.IntN(1e6)), int64(r.IntN(1e5)))
					c.TS = w.now.Unix() - r.Int64N([]int64{8 * 86400, 6 * 3600}[r.IntN(2)])
					rep.Usage = append(rep.Usage, c)
				}
			}
			devs[i].send(rep)
		}
		if seed%2 == 1 { // a2 and b1 share a quota
			v := w.pools(w.admn, "")
			w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", v.find(t, "b1***@gmail.com").ID), fmt.Sprintf(`{"into":%d}`, v.find(t, "a2***@gmail.com").ID), nil)
		}
		for who, b := range map[string]*browser{"boss": w.admn, "bob": bob} {
			v, by := w.pools(b, ""), "account"
			var me struct{ Dims []string }
			if b.ok("GET", "/api/me", "", &me); !slices.Contains(me.Dims, by) {
				by = "user"
			}
			for _, window := range []string{"5h", "weekly"} {
				want := map[string]float64{}
				running := 0
				for _, p := range v.Pools {
					for _, g := range p.Gauges {
						if g.Window != window {
							continue
						}
						some := false
						for _, m := range g.Members {
							want[m.Name] += m.USD
							some = some || m.USD > 0
						}
						if some {
							running++
						}
					}
				}
				u := w.cycle(b, "by="+by+"&cycle="+window)
				got, sum, drawn := map[string]float64{}, 0., 0.
				for _, x := range u.Rows {
					got[x.Name] = x.Weighted
					sum += x.Weighted
				}
				for name, usd := range want {
					if !near(got[name], usd) {
						t.Errorf("seed %d, %s, %s: %s used $%g, and $%g on the quota page", seed, who, window, name, got[name], usd)
					}
					delete(got, name)
				}
				for name, usd := range got {
					t.Errorf("seed %d, %s, %s: %s used $%g and is not on the quota page", seed, who, window, name, usd)
				}
				for _, d := range u.Daily {
					for _, usd := range d.Cost {
						drawn += usd
					}
				}
				if !near(sum, u.Total.Weighted) || !near(drawn, sum) || len(u.Cycles) != running {
					t.Errorf("seed %d, %s, %s: $%g in all, $%g in the rows and $%g in the chart; %d cycles, want %d", seed, who, window, u.Total.Weighted, sum, drawn, len(u.Cycles), running)
				}
			}
		}
	}
}

// When a window began tells something about the quota.
func TestWhoMayUseCycles(t *testing.T) {
	w := newWorld(t)
	bob, id := w.sub("bob", "")
	hers, his := w.device(0, "pc"), w.device(id, "vps")
	for i, d := range []*dev{hers, his} {
		name := []string{"main", "kid"}[i]
		d.send(api.Report{Accounts: []api.Account{acct(name, true)}, Quota: w.gauges(name, w.now, .5, .5, .5, .5), Usage: []api.Call{w.call(i+1, name, "gemini-4-neon", int64(i+1)*1000, 0)}})
	}
	for scopes, want := range map[string]int64{"own=uqad": 2000, "own=uq all=u": 2000, "all=uq": 3000, "own=q all=u": 2000, "own=u": -1, "own=q": -1, "own=u all=q": 2000, "": -1} {
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", id), "{"+see(scopes)+"}", nil)
		var me struct{ Cycles bool }
		bob.ok("GET", "/api/me", "", &me)
		code, text := bob.do("GET", "/api/usage?cycle=weekly", "")
		if allowed := want >= 0; me.Cycles != allowed || (code == 200) != allowed || !allowed && code != 403 {
			t.Errorf("%q: cycles %v, status %d", scopes, me.Cycles, code)
			continue
		}
		if want < 0 {
			continue
		}
		if u := w.cycle(bob, "cycle=weekly"); u.Total.Input != want {
			t.Errorf("%q: %d, want %d", scopes, u.Total.Input, want)
		}
		if known := strings.Contains(text, "m***n"); known {
			t.Errorf("%q: %s", scopes, text)
		}
	}
}
