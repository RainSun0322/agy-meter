package server

import (
	"fmt"
	"io"
	"log"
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
	Hours         [2]int

	Back, Older, Newer int
	Family             string
	Families           []string
	Choices            map[string][]option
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
		{"cycle=weekly&by=model&model=" + opus, "C=96", "25 23 18:00=64 23 19:00=32", "m 3p 12/22 20:00 - 12/29 20:00", "s***e@gmail.com"},  // less than 36 hours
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
			var most struct { // the overview, with the weeks of each pool
				Total    sum
				Families families
				Pools    []struct {
					ID       int64
					Name     string
					Total    sum
					Families families
					Rows     []usageRow
				}
			}
			b.ok("GET", "/api/spending", "", &most)
			all, i, each := 0., 0, map[string]float64{}
			divided := func(where string, got families, want map[string]float64) { // the quota page has a column for each family
				t.Helper()
				for f, usd := range want {
					if x := got[f]; usd > 0 && x == nil || x != nil && !near(x.Weighted, usd) {
						t.Errorf("seed %d, %s, %s: %+v of %s on the overview, and $%g on the quota page", seed, who, where, x, f, usd)
					}
				}
			}
			for _, p := range v.Pools {
				used, known, owner, column := map[string]float64{}, false, map[string]string{}, map[string]float64{}
				for _, m := range p.People {
					owner[m.Key] = m.Owner
				}
				for _, g := range p.Gauges {
					for _, m := range g.Members {
						if known = known || g.Window == "weekly"; g.Window == "weekly" && m.USD > 0 {
							used[owner[m.Key]] += m.USD
							column[g.Family] += m.USD
							each[g.Family] += m.USD
						}
					}
				}
				if !known {
					continue
				}
				if i == len(most.Pools) || most.Pools[i].ID != p.ID || most.Pools[i].Name != p.Name {
					t.Fatalf("seed %d, %s: no place for %s in %+v", seed, who, p.Name, most.Pools)
				}
				got, sum := most.Pools[i], 0.
				for _, usd := range used {
					sum += usd
				}
				if all, i = all+sum, i+1; !near(got.Total.Weighted, sum) {
					t.Errorf("seed %d, %s: $%g of %s on the overview, and $%g on the quota page", seed, who, got.Total.Weighted, p.Name, sum)
				}
				divided(p.Name, got.Families, column)
				for _, r := range got.Rows {
					if who == "boss" && !near(used[r.Name], r.Weighted) {
						t.Errorf("seed %d: %s used $%g of %s on the overview, and %v on the quota page", seed, r.Name, r.Weighted, p.Name, used)
					}
				}
			}
			if i != len(most.Pools) || !near(most.Total.Weighted, all) {
				t.Errorf("seed %d, %s: %d pools with $%g on the overview, want %d with $%g", seed, who, len(most.Pools), most.Total.Weighted, i, all)
			}
			divided("in all", most.Families, each)
		}
	}
}

// The sums of the overview are divided by family, and say which models they leave out.
func TestOverviewByFamily(t *testing.T) {
	w := newWorld(t)
	calls := []api.Call{}
	for i, model := range []string{"gemini-4-neon", "claude-opus-5-5", "mystery-2", "mystery-1", "mystery-2", "gemini-99-secret"} {
		calls = append(calls, w.call(i+1, "main", model, 1e6, 0))
	}
	calls = append(calls, w.call(9, "", "gemini-4-neon", 1e6, 0)) // nobody knows whose it is
	d := w.device(0, "pc")
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: calls})
	want := func(when, expected string) {
		t.Helper()
		var got struct {
			Families families
			Pools    []struct{ Families families }
		}
		w.admn.ok("GET", "/api/spending", "", &got)
		text := ""
		for _, x := range []families{got.Families, got.Pools[0].Families} {
			for _, f := range []string{"gemini", "3p"} {
				text += fmt.Sprintf("%s $%g %d %v, ", f, x[f].Weighted, x[f].Total(), x[f].Without)
			}
		}
		if len(got.Pools) != 1 || text != expected+expected {
			t.Errorf("%s: %s", when, text)
		}
	}
	want("seven days", "gemini $6 3000000 [Gemini 99 Secret], 3p $4 4000000 [Mystery 1 Mystery 2], ")
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: w.gauges("main", w.now, .5, .5, .5, .5)})
	want("a week of the quota", "gemini $3 2000000 [Gemini 99 Secret], 3p $4 4000000 [Mystery 1 Mystery 2], ")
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

// Day 100 is today, and slots do not matter here.
func TestWeekAgo(t *testing.T) {
	at := func(days ...float64) (out []int64) {
		for _, d := range days {
			out = append(out, int64(d*86400))
		}
		return
	}
	for _, x := range []struct {
		name  string
		from  float64 // of the running week
		known []int64
		used  []int64
		want  []string // for one week ago, two weeks ago and so on
	}{
		{"one after another", 97, at(83, 90, 97), at(83, 89, 90, 96, 97, 99), []string{"90-97", "83-90", "none", "none"}},
		{"the next one began later", 97, at(80, 89, 97), at(80, 86, 89, 95, 97), []string{"89-96", "80-87", "none"}},
		{"a week without any use", 97, at(80, 97), at(80, 86, 97), []string{"none", "80-87", "none"}},
		{"ended early", 97, at(86, 93, 97), at(86, 92, 93, 96, 97), []string{"93-97", "86-93", "none"}},
		{"no reading", 97, at(97), at(84, 89.5, 91, 96.5, 97), []string{"about 90-97", "about 83-90", "none"}},
		{"no reading, and a break before", 97, at(97), at(89.75, 90, 96.5, 97), []string{"about 89.75-96.75", "none"}},
		{"no reading for a while", 97, at(70, 97), at(70, 76, 80, 85, 97), []string{"none", "about 80-87", "70-77", "none"}},
		{"used shortly after the end", 97, at(89, 97), at(89, 96.5, 97), []string{"89-96", "none"}},
		{"not begun yet", 99, at(90), at(90, 95), []string{"90-97", "none"}},
		{"nobody knows since when", 0, at(73, 80), at(73, 80, 86, 95), []string{"?", "80-87", "73-80", "none"}},
		{"never a reading", 0, nil, at(90, 99), []string{"?", "?"}},
		{"never used", 99, nil, nil, []string{"none"}},
	} {
		weeks := weeksBefore(int64(x.from*86400), 100*86400, 0, x.known, x.used)
		for i, want := range x.want {
			c, known := weeks.at(i + 1)
			got := "?"
			if known && c == nil {
				got = "none"
			}
			if c != nil && !c.lost {
				got = fmt.Sprintf("%g-%g", float64(c.from)/86400, float64(c.to)/86400)
			}
			if c != nil && c.About {
				got = "about " + got
			}
			if got != want {
				t.Errorf("%s: %s %d weeks ago, want %s", x.name, got, i+1, want)
			}
		}
	}
}

// Quotas are played through whose weeks begin with the first use after the last one has ended, or
// after Google has reset it early. With a reading in every week, all of them are known. With readings
// in the last two weeks only, like after an upgrade, the others have to be worked out.
func TestEarlierWeeks(t *testing.T) {
	const day = 86400
	type played struct {
		from, to     int64
		tokens       map[string]int64 // by account
		pool, family string
	}
	for seed := range uint64(16) {
		r, w, readings := rand.New(rand.NewPCG(seed, 11)), newWorld(t), []bool{true, false}[seed%2]
		w.now = w.now.Add(time.Duration(r.IntN(7*day)) * time.Second)
		now, n := w.now.Unix(), 0
		devs, reps := map[string]*dev{"a1": w.device(0, "pc"), "a2": w.device(0, "vps"), "a3": w.device(0, "nas")}, map[string]*api.Report{}
		email := func(name string) string { return name + "***@gmail.com" }
		for name := range devs {
			reps[name] = &api.Report{Accounts: []api.Account{{Key: key(name), Email: email(name), Current: true}}}
		}
		all := [][]*played{}
		for _, members := range [][]string{{"a1"}, {"a2", "a3"}} {
			for _, f := range []string{"gemini", "3p"} {
				var weeks []*played
				var seen []func() // readings, by week
				for t := now - int64(60+r.IntN(40))*day; t < now-600; t += 600 + r.Int64N([]int64{3600, 14 * 3600, 26 * 3600, 12 * day}[min(3, r.IntN(24)/7)]) {
					t += 5 + r.Int64N(45) - t%60 // neither a minute nor a slot ends in the next seconds
					name := members[r.IntN(len(members))]
					if len(weeks) == 0 || t >= weeks[len(weeks)-1].to || readings && r.IntN(80) == 0 {
						weeks = append(weeks, &played{from: t, to: t + week, tokens: map[string]int64{}, pool: email(members[0]), family: f})
						end := t + week
						seen = append(seen, func() {
							reps[name].Quota = append(reps[name].Quota, api.Reading{Acct: key(name), Bucket: f + "-weekly", Window: "weekly", Remaining: .5, ResetAt: end + int64(r.IntN(2)), At: t + 5})
						})
					}
					n++
					c := w.call(n, name, map[string]string{"gemini": "gemini-4-neon", "3p": "claude-opus-5-5"}[f], 1000+r.Int64N(1e6), 0)
					c.TS = t
					x := weeks[len(weeks)-1]
					x.tokens[email(name)] += c.Input
					if r.IntN(3) == 0 {
						first := seen[len(seen)-1]
						seen[len(seen)-1] = func() {
							first()
							reps[name].Quota = append(reps[name].Quota, api.Reading{Acct: key(name), Bucket: f + "-weekly", Window: "weekly", Remaining: .4, ResetAt: x.to, At: t + 5})
						}
					}
					reps[name].Usage = append(reps[name].Usage, c)
				}
				for i, tell := range seen {
					if readings || i >= len(seen)-2 {
						tell()
					}
				}
				all = append(all, weeks)
			}
		}
		for name, d := range devs {
			for rep := reps[name]; len(rep.Usage) > 0 || len(rep.Quota) > 0; {
				u, q := min(len(rep.Usage), api.MaxBatch), min(len(rep.Quota), api.MaxBatch)
				if code, _ := d.send(api.Report{Accounts: rep.Accounts, Usage: rep.Usage[:u], Quota: rep.Quota[:q]}); code != 200 {
					t.Fatal(code)
				}
				rep.Usage, rep.Quota = rep.Usage[u:], rep.Quota[q:]
			}
		}
		w.s.db.Exec(`UPDATE accounts SET pool_id=(SELECT pool_id FROM accounts WHERE email LIKE 'a2%') WHERE email LIKE 'a3%'; UPDATE pools SET name='a2***@gmail.com' WHERE id=(SELECT pool_id FROM accounts WHERE email LIKE 'a2%')`)

		// What each number of weeks should show, if all are known.
		want, sums, left := map[int]map[string]int64{}, map[string]int64{}, map[int]bool{}
		times := map[int][]string{}
		loc := time.FixedZone("", 8*3600)
		for _, weeks := range all {
			ago, next := 0, now
			for i := len(weeks) - 1; i >= 0; i-- {
				x := weeks[i]
				if i < len(weeks)-1 || x.to <= now {
					ago += 1 + int((next-min(x.to, next))/week)
				}
				if want[ago] == nil {
					want[ago] = map[string]int64{}
				}
				for name, tokens := range x.tokens {
					want[ago][name] += tokens
					sums[name] += tokens
				}
				times[ago] = append(times[ago], fmt.Sprintf("%s %s %s %s", x.pool, x.family, time.Unix(x.from, 0).In(loc).Format("1/2 15:04"), time.Unix(min(x.to, next), 0).In(loc).Format("1/2 15:04")))
				if ago == 0 {
					times[ago][len(times[ago])-1] = fmt.Sprintf("%s %s %s %s", x.pool, x.family, time.Unix(x.from, 0).In(loc).Format("1/2 15:04"), time.Unix(x.to, 0).In(loc).Format("1/2 15:04"))
				}
				next, left[ago] = x.from, true
			}
		}
		for ago, before := 0, 0; ; {
			u := w.cycle(w.admn, fmt.Sprintf("cycle=weekly&by=account&back=%d", ago))
			if u.Back != ago || u.Newer != before {
				t.Errorf("seed %d, %d weeks ago: %d with %d and %d next to it", seed, ago, u.Back, u.Older, u.Newer)
			}
			delete(left, ago)
			got, drawn, told := map[string]int64{}, int64(0), []string{}
			for _, x := range u.Rows {
				got[x.Name] = x.Input
				sums[x.Name] -= x.Input
			}
			for _, d := range u.Daily {
				for _, tokens := range d.Tokens {
					drawn += tokens
				}
			}
			for _, c := range u.Cycles {
				told = append(told, fmt.Sprintf("%s %s %s %s", c.Pool, c.Family, c.From, c.To))
				if c.About && (readings || ago == 0) {
					t.Errorf("seed %d, %d weeks ago: %+v should be known", seed, ago, c)
				}
			}
			slices.Sort(told)
			slices.Sort(times[ago])
			if drawn != u.Total.Input || len(u.Outside) > 0 || (len(u.Rows) == 0) != (len(u.Cycles) == 0) {
				t.Errorf("seed %d, %d weeks ago: %d in the chart and %d in all, without %v, in %v", seed, ago, drawn, u.Total.Input, u.Outside, u.Cycles)
			}
			if readings && (fmt.Sprint(got) != fmt.Sprint(want[ago]) || !slices.Equal(told, times[ago])) {
				t.Errorf("seed %d, %d weeks ago: %v in %v\nwant %v in %v", seed, ago, got, told, want[ago], times[ago])
			}
			if before = ago; ago == 0 {
				if ago = w.cycle(w.admn, "cycle=weekly&back=1").Back; ago == 0 {
					t.Fatalf("seed %d: nothing before this week", seed)
				}
				before = 0
			} else if ago = u.Older; ago == 0 {
				break
			}
		}
		if delete(left, 0); readings && len(left) > 0 {
			t.Errorf("seed %d: nothing leads to %v", seed, left)
		}
		for name, missing := range sums { // each call belongs to one week
			if missing != 0 {
				t.Errorf("seed %d: %d tokens of %s are missing", seed, missing, name)
			}
		}

		// One quota pool and one family have a single week at a time, whatever the others do.
		pools := map[string]string{}
		for _, p := range w.cycle(w.admn, "by=pool&days=200").Rows {
			pools[p.Name] = p.Key
		}
		for _, weeks := range all {
			pool, f, total := weeks[0].pool, weeks[0].family, int64(0)
			var expected []string
			for i := len(weeks) - 1; i >= 0; i-- {
				x, to := weeks[i], weeks[i].to
				for _, tokens := range x.tokens {
					total += tokens
				}
				if i < len(weeks)-1 {
					to = min(to, weeks[i+1].from)
				} else if to > now {
					for _, tokens := range x.tokens { // it is running
						total -= tokens
					}
					continue
				}
				expected = append(expected, fmt.Sprintf("%s to %s, %d", time.Unix(x.from, 0).In(loc).Format("1/2 15:04"), time.Unix(to, 0).In(loc).Format("1/2 15:04"), func() (n int64) {
					for _, tokens := range x.tokens {
						n += tokens
					}
					return
				}()))
			}
			found, back, before := []string{}, 1, 0
			for back > 0 {
				u := w.cycle(w.admn, fmt.Sprintf("cycle=weekly&family=%s&pool=%s&back=%d", f, pools[pool], back))
				if len(u.Cycles) != 1 || u.Cycles[0].Pool != pool || u.Cycles[0].Family != f || u.Family != f || u.Newer != before || len(u.Families) != 2 || len(u.Choices["pool"]) != 2 {
					t.Fatalf("seed %d, %s of %s, %d weeks ago: %+v", seed, f, pool, back, u)
				}
				c := u.Cycles[0]
				found, total = append(found, fmt.Sprintf("%s to %s, %d", c.From, c.To, u.Total.Input)), total-u.Total.Input
				from, _ := time.Parse(time.DateOnly, u.From)
				if to, _ := time.Parse(time.DateOnly, u.To); to.Sub(from) > 7*24*time.Hour || len(u.Daily) > map[string]int{"day": 8, "hour": 37}[u.Bar] {
					t.Errorf("seed %d, %s of %s, %d weeks ago: %s to %s in %d columns", seed, f, pool, back, u.From, u.To, len(u.Daily))
				}
				before, back = u.Back, u.Older
			}
			if readings && !slices.Equal(found, expected) || total != 0 {
				t.Errorf("seed %d, %s of %s: %v without %d\nwant %v", seed, f, pool, found, total, expected)
			}
		}
	}
}

// The weeks of one pool are found whatever the others do, and those of Gemini apart from those of
// Claude, which can lie days before.
func TestEarlierWeeksOfOnePool(t *testing.T) {
	w := newWorld(t) // 20:00 on the 23rd in Shanghai
	bob, id := w.sub("bob", "")
	pc, vps := w.device(0, "pc"), w.device(id, "vps")
	const day = 24 * time.Hour
	n := 0
	call := func(account, model string, days float64, millions int64) api.Call {
		n++
		c := w.call(n, account, model, millions*1e6, 0)
		c.TS = w.now.Add(-time.Duration(days * float64(day))).Unix()
		return c
	}
	began := func(account, bucket string, days float64) api.Reading { // the running week
		return api.Reading{Acct: key(account), Bucket: bucket, Window: "weekly", Remaining: .5, ResetAt: w.now.Add(7*day - time.Duration(days*float64(day))).Unix(), At: w.now.Unix()}
	}
	const neon, opus = "gemini-4-neon", "claude-opus-5-5"
	pc.send(api.Report{Accounts: []api.Account{acct("main", true), acct("spare", true), acct("fresh", true)},
		Quota: []api.Reading{began("main", "gemini-weekly", .5), began("main", "3p-weekly", 4), began("spare", "gemini-weekly", 1), began("fresh", "gemini-weekly", 2)},
		Usage: []api.Call{
			call("main", neon, .4, 1), call("main", neon, 2, 2), call("main", neon, 7, 4), call("main", neon, 8, 8), call("main", neon, 14, 16),
			call("main", opus, 3, 32), call("main", opus, 6, 64), call("main", opus, 10, 128),
			call("spare", neon, .5, 256), call("spare", neon, 20, 512), call("spare", neon, 21, 1024), // nothing in between
			call("fresh", neon, 1, 2048),
		}})
	vps.send(api.Report{Accounts: []api.Account{acct("kid", true)}, Quota: []api.Reading{began("kid", "gemini-weekly", .5), began("kid", "3p-weekly", 4)}, Usage: []api.Call{call("kid", neon, .3, 4096)}})
	weeks := func(account, bucket string, ago ...float64) { // earlier readings
		for _, days := range ago {
			reset := w.now.Add(7*day - time.Duration(days*float64(day))).Unix()
			if _, err := w.s.db.Exec(`INSERT INTO weeks SELECT id,?,?,? FROM accounts WHERE key=?`, bucket, reset, reset-day.Milliseconds()/1000, key(account)); err != nil {
				t.Fatal(err)
			}
		}
	}
	weeks("main", "gemini-weekly", 7.5, 14.5)
	weeks("main", "3p-weekly", 11)
	weeks("spare", "gemini-weekly", 21.5)
	v := w.pools(w.admn, "")
	main, kid := v.find(t, "m***n@gmail.com").ID, v.find(t, "k***d@gmail.com").ID
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", kid), fmt.Sprintf(`{"into":%d}`, main), nil)
	pool := map[string]string{"all": "", "main": fmt.Sprintf("&pool=%d", main), "spare": fmt.Sprintf("&pool=%d", v.find(t, "s***e@gmail.com").ID), "fresh": fmt.Sprintf("&pool=%d", v.find(t, "f***h@gmail.com").ID)}
	show := func(b *browser, query string) string {
		t.Helper()
		u := w.cycle(b, "cycle=weekly&"+query)
		out := []string{}
		for _, c := range u.Cycles {
			out = append(out, fmt.Sprintf("%s %s %s - %s", c.Pool[:1], c.Family, c.From, c.To))
		}
		return fmt.Sprintf("%q of %v, %d between %d and %d: %d in [%s], %s:%d to %s:%d", u.Family, u.Families, u.Back, u.Older, u.Newer, u.Total.Input/1e6, strings.Join(out, ", "), u.From[5:], u.Hours[0], u.To[5:], u.Hours[1])
	}
	const gemini, claude = "m gemini 12/16 08:00 - 12/23 08:00", "m 3p 12/12 20:00 - 12/19 20:00"
	for _, x := range [][2]string{
		{"back=1", `"" of [3p gemini], 1 between 2 and 0: 198 in [` + claude + ", " + gemini + "], 12-12:20 to 12-23:8"}, // like pages of older versions
		{"back=1&family=auto", `"" of [3p gemini], 1 between 2 and 0: 198 in [` + claude + ", " + gemini + "], 12-12:20 to 12-23:8"},
		{"back=1&family=auto" + pool["main"], `"gemini" of [3p gemini], 1 between 2 and 0: 6 in [` + gemini + "], 12-16:8 to 12-23:8"},
		{"back=2&family=gemini" + pool["main"], `"gemini" of [3p gemini], 2 between 0 and 1: 24 in [m gemini 12/9 08:00 - 12/16 08:00], 12-09:8 to 12-16:8`},
		{"back=1&family=3p" + pool["main"], `"3p" of [3p gemini], 1 between 0 and 0: 192 in [` + claude + "], 12-12:20 to 12-19:20"},
		{"back=5&family=3p" + pool["main"], `"3p" of [3p gemini], 1 between 0 and 0: 192 in [` + claude + "], 12-12:20 to 12-19:20"},
		{"back=1&family=auto" + pool["main"] + "&model=" + opus, `"3p" of [3p], 1 between 0 and 0: 192 in [` + claude + "], 12-12:20 to 12-19:20"},
		{"back=1&family=gemini&model=" + opus, `"3p" of [3p], 1 between 0 and 0: 192 in [` + claude + "], 12-12:20 to 12-19:20"},
		{"back=1" + pool["spare"], `"" of [gemini], 2 between 0 and 0: 1536 in [s gemini 12/2 08:00 - 12/9 08:00], 12-02:8 to 12-09:9`}, // not the week that the others had
		{"back=1&family=3p" + pool["spare"], `"gemini" of [gemini], 2 between 0 and 0: 1536 in [s gemini 12/2 08:00 - 12/9 08:00], 12-02:8 to 12-09:9`},
		{"back=0&family=auto" + pool["main"], `"" of [3p gemini], 0 between 0 and 0: 4129 in [m 3p 12/19 20:00 - 12/26 20:00, m gemini 12/23 08:00 - 12/30 08:00], 12-19:20 to 12-23:21`},
		{"back=0&family=gemini" + pool["main"], `"gemini" of [3p gemini], 0 between 0 and 0: 4097 in [m gemini 12/23 08:00 - 12/30 08:00], 12-23:8 to 12-23:21`},
		{"back=0&family=3p" + pool["spare"], `"" of [gemini], 0 between 0 and 0: 256 in [s gemini 12/22 20:00 - 12/29 20:00], 12-22:20 to 12-23:21`},
	} {
		if got := show(w.admn, x[0]); got != x[1] {
			t.Errorf("%s:\n got %s\nwant %s", x[0], got, x[1])
		}
	}
	if got := show(w.admn, "back=1&family=auto"+pool["fresh"]); !strings.HasPrefix(got, `"" of [], 1 between 0 and 0: 0 in [], `) {
		t.Error("a pool without a past:", got)
	}
	// Every pool that was used before can be chosen.
	for _, query := range []string{"back=1", "back=2", "back=1&family=auto" + pool["main"], "back=1" + pool["spare"]} {
		names := []string{}
		for _, o := range w.cycle(w.admn, "cycle=weekly&"+query).Choices["pool"] {
			names = append(names, fmt.Sprint(o.Name, o.Empty))
		}
		if fmt.Sprint(names) != "[m***n@gmail.comfalse s***e@gmail.comfalse]" {
			t.Errorf("%s: %v", query, names)
		}
	}
	// What others in the family have used before is not told.
	for scopes, want := range map[string]string{"own=uqad": `"" of [], 1 between 0 and 0: 0 in [], `, "own=uqad family=uqa": `"gemini" of [3p gemini], 1 between 2 and 0: 6 in [`} {
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", id), "{"+see(scopes)+"}", nil)
		if got := show(bob, "back=1&family=auto"); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %s", scopes, got)
		}
	}
}

// What was used once, long ago, is found although the same account was used for something else ever
// since.
func TestEarlierWeeksOfSomethingRare(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	var calls []api.Call
	add := func(model string, days int) {
		c := w.call(len(calls)+1, "main", model, 1, 0)
		c.TS = w.now.AddDate(0, 0, -days).Unix()
		calls = append(calls, c)
	}
	for day := range 280 {
		add("gemini-4-neon", day+1)
	}
	add("claude-opus-5-5", 200)
	add("gemini-4-carbon", 1)
	add("gemini-4-helium", 279)
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: calls, Quota: []api.Reading{
		{Acct: key("main"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: w.now.Add(100 * time.Hour).Unix(), At: w.now.Unix()},
		{Acct: key("main"), Bucket: "3p-weekly", Window: "weekly", Remaining: 1, At: w.now.Unix()}}})
	for query, want := range map[string]string{
		"family=auto":                       "gemini, 1 between 2 and 0: 7",
		"family=3p":                         "3p, 28 between 0 and 0: 1",
		"family=auto&model=claude-opus-5-5": "3p, 28 between 0 and 0: 1",
		"family=auto&model=gemini-4-helium": "gemini, 40 between 0 and 0: 1",
		"family=auto&model=gemini-4-carbon": ", 1 between 0 and 0: 0", // not before this week
	} {
		u := w.cycle(w.admn, "cycle=weekly&back=1&"+query)
		if got := fmt.Sprintf("%s, %d between %d and %d: %d", u.Family, u.Back, u.Older, u.Newer, u.Total.Calls); got != want {
			t.Errorf("%s: %s, want %s", query, got, want)
		}
	}
}

// An account that has joined others keeps the weeks it had before.
func TestWeeksBeforeJoining(t *testing.T) {
	w := newWorld(t)
	devs, start, n := map[string]*dev{"main": w.device(0, "pc"), "spare": w.device(0, "vps")}, w.now, 0
	after := func(days int) time.Time { return start.AddDate(0, 0, days) }
	for _, x := range []struct {
		day     int
		account string
		tokens  int64
		began   int // the week that agy shows
	}{
		{0, "main", 1, 0}, {3, "spare", 10, 3}, {6, "main", 2, 0}, {8, "main", 4, 8}, {9, "spare", 20, 3}, {11, "spare", 40, 11}, {13, "spare", 80, 11}, {14, "main", 8, 8},
		{16, "main", 16, 16}, {17, "spare", 160, 16}, // it is one of the family now
	} {
		w.now = after(x.day)
		n++
		c := w.call(n, x.account, "gemini-4-neon", x.tokens, 0)
		c.TS = w.now.Unix()
		devs[x.account].send(api.Report{Accounts: []api.Account{acct(x.account, true)}, Usage: []api.Call{c}, Quota: []api.Reading{
			{Acct: key(x.account), Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: after(x.began + 7).Unix(), At: w.now.Unix()}}})
	}
	ps := w.pools(w.admn, "")
	into, from := ps.find(t, "m***n@gmail.com").ID, ps.find(t, "s***e@gmail.com").ID
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", from), fmt.Sprintf(`{"into":%d}`, into), nil)
	for back, want := range []string{
		"[m***n@gmail.com=16 s***e@gmail.com=160] in [1/8 20:00-1/15 20:00], 2027-01-08 to 2027-01-09, 0 between 0 and 0",
		"[m***n@gmail.com=12 s***e@gmail.com=120] in [12/31 20:00-1/7 20:00 1/3 20:00-1/8 20:00], 2026-12-31 to 2027-01-08, 1 between 2 and 0",
		"[m***n@gmail.com=3 s***e@gmail.com=30] in [12/23 20:00-12/30 20:00 12/26 20:00-1/2 20:00], 2026-12-23 to 2027-01-02, 2 between 0 and 1",
		"[m***n@gmail.com=3 s***e@gmail.com=30] in [12/23 20:00-12/30 20:00 12/26 20:00-1/2 20:00], 2026-12-23 to 2027-01-02, 2 between 0 and 1", // there is no third one
	} {
		u := w.cycle(w.admn, fmt.Sprintf("cycle=weekly&by=account&back=%d", back))
		rows, cs := []string{}, []string{}
		for _, r := range u.Rows {
			rows = append(rows, fmt.Sprintf("%s=%d", r.Name, r.Input))
		}
		for _, c := range u.Cycles {
			cs = append(cs, c.From+"-"+c.To)
		}
		slices.Sort(rows)
		if got := fmt.Sprintf("%v in %v, %s to %s, %d between %d and %d", rows, cs, u.From, u.To, u.Back, u.Older, u.Newer); got != want {
			t.Errorf("%d back:\n%s\n%s", back, got, want)
		}
	}
	for _, q := range []string{"cycle=weekly&back=-1", "cycle=weekly&back=x", "cycle=weekly&back=9999", "cycle=5h&back=1"} {
		if code, _ := w.admn.do("GET", "/api/usage?"+q, ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
}

// Up to 0.2.7 only the last reading was kept.
func TestWeeksOfOlderVersions(t *testing.T) {
	dir := t.TempDir()
	open := func() *Server {
		s, err := Open(Config{Data: dir, Log: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	weeks := func(s *Server) (out string) {
		s.db.QueryRow(`SELECT group_concat(account_id||' '||bucket||' '||reset_at||' '||at,', ') FROM weeks`).Scan(&out)
		return
	}
	s := open()
	if _, err := s.db.Exec(`INSERT INTO users(username,group_id,salt,created_at) VALUES('boss',1,x'00',0);
		INSERT INTO pools(name) VALUES('p');
		INSERT INTO accounts(user_id,key,email,pool_id,seen_at) VALUES(1,'k','m***n',1,0);
		INSERT INTO quota VALUES(1,'gemini-weekly',.5,2000000,1500000,1),(1,'gemini-5h',.5,1510000,1500000,1),(1,'3p-weekly',1,0,1500000,1);
		DROP TABLE weeks`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, x := range []struct{ query, want string }{
		{``, "1 gemini-weekly 2000000 1500000"},
		{`UPDATE quota SET reset_at=2600000, at=2100000 WHERE bucket='gemini-weekly'`, "1 gemini-weekly 2000000 1500000, 1 gemini-weekly 2600000 2100000"}, // by an older version
		{`DELETE FROM accounts`, ""},
	} {
		s = open()
		s.db.Exec(x.query)
		s.Close()
		s = open()
		if got := weeks(s); got != x.want {
			t.Errorf("%q, want %q", got, x.want)
		}
		s.Close()
	}
}
