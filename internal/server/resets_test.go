package server

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// The window goes on after a reset, so only the amount tells. Calls that were set aside too much for
// make it grow as well.
func TestWhatIsAReset(t *testing.T) {
	type at struct {
		after time.Duration
		left  [4]float64 // of both windows of Gemini, and of the others
	}
	buckets := []string{"gemini-5h", "gemini-weekly", "3p-5h", "3p-weekly"}
	low := [4]float64{.7, .25, .9, .6}
	for _, x := range []struct {
		name, plan string
		used       bool // something is known to have been used
		steps      []at
		want       string // what was reset, and at which step
	}{
		{"nobody has used it since", "pro", false, []at{{0, low}, {time.Hour, [4]float64{1, 1, 1, 1}}}, "gemini-5h 1, gemini-weekly 1, 3p-5h 1, 3p-weekly 1"},
		{"somebody has", "pro", false, []at{{0, low}, {time.Hour, [4]float64{.9, .985, .97, .99}}, {time.Hour, [4]float64{.8, .96, .97, .99}}}, "gemini-5h 1, gemini-weekly 1, 3p-5h 1, 3p-weekly 1"},
		{"in two steps", "pro", false, []at{{0, [4]float64{.6, .5, .9, .9}}, {time.Hour, [4]float64{.8, .8, .9, .9}}, {10 * time.Second, [4]float64{.97, .99, .9, .9}}}, "gemini-5h 1, gemini-weekly 1"},
		{"only one of them", "pro", false, []at{{0, low}, {time.Hour, [4]float64{1, 1, .92, .63}}}, "gemini-5h 1, gemini-weekly 1"},
		{"twice", "pro", false, []at{{0, low}, {time.Minute, [4]float64{1, 1, 1, 1}}, {30 * time.Hour, [4]float64{0, .4, 0, .99}}, {time.Hour, [4]float64{0, 1, 0, .99}}}, "gemini-weekly 3, 3p-weekly 1"},
		{"when little was used", "pro", true, []at{{0, [4]float64{.95, .97, .99, .98}}, {time.Hour, [4]float64{1, 1, 1, 1}}}, "gemini-5h 1, gemini-weekly 1, 3p-5h 1, 3p-weekly 1"},
		{"five hours only", "pro", true, []at{{0, [4]float64{.5, .5, .5, .5}}, {time.Hour, [4]float64{1, .5, .5, .5}}}, "gemini-5h 1"},
		{"a large quota", "ultra5", false, []at{{0, [4]float64{.9, .88, .9, .9}}, {time.Hour, [4]float64{.95, .985, .9, .9}}}, "gemini-5h 1, gemini-weekly 1"},
		{"no plan", "", false, []at{{0, [4]float64{.7, .5, .9, .7}}, {time.Hour, [4]float64{.9, .97, .95, .985}}}, "gemini-5h 1, gemini-weekly 1, 3p-5h 1, 3p-weekly 1"},

		{"the same without a plan", "", false, []at{{0, [4]float64{.7, .7, .9, .7}}, {time.Hour, [4]float64{.9, .985, .95, .985}}}, ""},
		{"calls give back", "pro", true, []at{{0, [4]float64{.6, .9, .4, .85}}, {time.Hour, [4]float64{.95, .985, .93, .97}}}, ""},
		{"the first call is cancelled", "pro", false, []at{{0, [4]float64{.85, .97, .8, .95}}, {time.Hour, [4]float64{1, 1, 1, 1}}}, ""},
		{"an old screen for some seconds", "pro", true, []at{{0, low}, {time.Hour, [4]float64{.95, .97, .98, .97}}, {8 * time.Second, [4]float64{.69, .24, .9, .59}}, {time.Hour, [4]float64{.6, .22, .9, .59}}}, ""},
	} {
		w := newWorld(t)
		d, start, noticed := w.device(0, "pc"), w.now, map[int64]int{}
		for i, s := range x.steps {
			w.now = w.now.Add(s.after)
			noticed[w.now.Unix()] = i
			rep := api.Report{Accounts: []api.Account{{Key: key("main"), Email: "main***@gmail.com", Current: true}}}
			if i == 0 && x.used {
				rep.Usage = []api.Call{w.call(1, "main", "gemini-4-neon", 1e6, 0), w.call(2, "main", "claude-opus-5-5", 1e6, 0)}
			}
			for j, b := range buckets {
				ends := start.Add([]time.Duration{270 * time.Minute, 150 * time.Hour}[j%2])
				if s.left[j] == 0 {
					continue // its window is over
				}
				r := api.Reading{Acct: key("main"), Bucket: b, Remaining: s.left[j], ResetAt: ends.Unix(), At: w.now.Unix()}
				if _, r.Window, _ = strings.Cut(b, "-"); r.Remaining == 1 {
					r.ResetAt = 0
				}
				rep.Quota = append(rep.Quota, r)
			}
			d.send(rep)
			if i == 0 {
				w.plan("main***@gmail.com", x.plan)
				w.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":120,"3p-weekly":90}}`, nil)
			}
			if v := w.pools(w.admn, "").Pools[0]; slices.ContainsFunc(v.Gauges, func(g *gauge) bool { return g.RefilledAt == w.now.Unix() }) {
				t.Errorf("%s: too early", x.name)
			}
		}
		w.now = w.now.Add(time.Minute)
		w.s.hooks.evaluate(context.Background(), true)
		var got []string
		for _, g := range w.pools(w.admn, "").Pools[0].Gauges {
			if g.RefilledAt > 0 {
				got = append(got, fmt.Sprint(g.Bucket, " ", noticed[g.RefilledAt]))
			}
		}
		if s := strings.Join(got, ", "); s != x.want {
			t.Errorf("%s: %q, want %q", x.name, s, x.want)
		}
		var open int
		if w.s.db.QueryRow(`SELECT count(*) FROM resets WHERE sure=0`).Scan(&open); open > 0 {
			t.Errorf("%s: %d undecided", x.name, open)
		}
	}
}

// Without the end of the window, "all is left" can also be about a quota that somebody has on their
// own and never used, for example because they have left the family.
func TestResetsOfASharedQuota(t *testing.T) {
	full := said{1, 0, 1, 0}
	for _, x := range []struct {
		name  string
		who   string // reads next
		what  said
		found bool
	}{
		{"nobody else says so", "mum", full, false},
		{"the quota of the others goes on", "dad", said{.24, 96, .69, 2}, false},
		{"he says so, too", "dad", full, true},
		{"she uses it", "mum", said{.98, 96, .95, 2}, true},
		{"he uses it", "dad", said{.98, 96, .95, 2}, true},
	} {
		w := newWorld(t)
		d := map[string]*dev{"dad": w.device(0, "pc"), "mum": w.device(0, "laptop")}
		for who, d := range d {
			d.send(w.asked(said{.25, 96, .7, 2}, who))
		}
		v := w.pools(w.admn, "")
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", v.Pools[1].ID), fmt.Sprintf(`{"into":%d,"name":"home"}`, v.Pools[0].ID), nil)
		w.now = w.now.Add(time.Hour)
		at := w.now.Unix()
		d["mum"].send(w.asked(full, "mum"))
		for range 3 {
			w.now = w.now.Add(time.Minute)
			w.s.hooks.evaluate(context.Background(), true)
		}
		if g := w.pools(w.admn, "").Pools[0].gauge("gemini-weekly"); g.RefilledAt != 0 {
			t.Errorf("%s: she alone is believed", x.name)
		}
		if x.what.weekIn > 0 { // the same windows as before
			x.what.weekIn, x.what.fiveIn = x.what.weekIn-w.now.Sub(time.Unix(at, 0)).Hours()-1, x.what.fiveIn-w.now.Sub(time.Unix(at, 0)).Hours()-1
		}
		d[x.who].send(w.asked(x.what, x.who))
		w.now = w.now.Add(time.Minute)
		w.s.hooks.evaluate(context.Background(), true)
		p, want := w.pools(w.admn, "").Pools[0], map[bool]int64{true: at}[x.found]
		if a, b := p.gauge("gemini-weekly"), p.gauge("gemini-5h"); a.RefilledAt != want || b.RefilledAt != want {
			t.Errorf("%s: reset at %d and %d, want %d", x.name, a.RefilledAt, b.RefilledAt, want)
		}
	}
}

// Everybody has the whole quota again after a reset. What was used before still shows.
func TestUseAfterAReset(t *testing.T) {
	h, in := newHome(t), newInbox(t)
	const neon = "gemini-4-neon"
	h.limit(h.family, fmt.Sprintf(`{"1":{"gemini-weekly":21},"%d":{"gemini-weekly":29.5}}`, h.id))
	h.admn.ok("POST", "/api/webhooks", fmt.Sprintf(`{"name":"h","kind":"json","url":"%s","thresholds":[50],"on_reset":true,"on_limit":true,"pools":[%d],"buckets":["gemini-weekly"]}`, in.url, h.family), nil)
	shows := func() string {
		p := h.pools(h.admn, "").find(t, "family")
		g, out := p.gauge("gemini-weekly"), []string{}
		for _, m := range g.Members {
			out = append(out, fmt.Sprintf("%s %.4g/%.4g", strings.TrimSuffix(m.Name, "***@gmail.com"), m.USD, m.All))
		}
		slices.Sort(out)
		e, err := h.s.estimates(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s, others %.4g/%.4g, a Pro plan is $%.4g", strings.Join(out, ", "), math.Round(g.OtherUSD*100)/100, math.Round(g.OtherAllUSD*100)/100, e["gemini-weekly"].USD)
	}
	step := func(when string, after time.Duration, numbers, alerts, messages string) {
		t.Helper()
		h.now = h.now.Add(after)
		h.s.hooks.evaluate(context.Background(), true)
		h.s.hooks.deliver(context.Background())
		if a, b, c := shows(), h.alerts(h.admn, ""), events(in.take()); a != numbers || b != alerts || c != messages {
			t.Errorf("%s: %q, over %q, told %q", when, a, b, c)
		}
	}
	h.report(.4, h.spend("dad", neon, 12), h.spend("mum", neon, 9), h.spend("kid", neon, 30))
	step("before", 0, "dad 12/0, kid 30/0, mum 9/0, others 9/0, a Pro plan is $85", "family/bob/gemini 30/29.5!", "quota_low:gemini-weekly:50 limit_exceeded:gemini-weekly:0")
	h.now = h.now.Add(time.Hour)
	h.report(1)
	step("a moment after", time.Second, "dad 12/0, kid 30/0, mum 9/0, others 0/0, a Pro plan is $0", "family/bob/gemini 30/29.5!", "")
	step("after", time.Minute, "dad 0/12, kid 0/30, mum 0/9, others 0/9, a Pro plan is $0", "", "quota_reset:gemini-weekly:0")
	h.now = h.now.Add(time.Hour)
	h.report(.75, h.spend("kid", neon, 20))
	step("in use again", 0, "dad 0/12, kid 20/50, mum 0/9, others 5/14, a Pro plan is $80", "", "")
	h.report(.6, h.spend("kid", neon, 10), h.spend("dad", neon, 2))
	step("over it again", 0, "dad 2/14, kid 30/60, mum 0/9, others 8/17, a Pro plan is $80", "family/bob/gemini 30/29.5!", "limit_exceeded:gemini-weekly:0")

	// Her account was no part of the family until now, and has noticed the reset a little later.
	h.now = h.now.Add(20 * time.Hour)
	h.admn.ok("PUT", "/api/admin/accounts/2", `{"pool":0}`, nil)
	step("without her", 0, "dad 2/14, kid 30/60, others 8/17, a Pro plan is $80", "family/bob/gemini 30/29.5!", "") // but it is known to be the same quota
	h.s.db.Exec(`UPDATE resets SET at=at+600 WHERE account_id=2`)
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.pool("mum")), fmt.Sprintf(`{"into":%d}`, h.family), nil)
	step("with her again", 0, "dad 2/14, kid 30/60, mum 0/9, others 8/17, a Pro plan is $80", "family/bob/gemini 30/29.5!", "")

	h.report(.99, h.spend("mum", neon, 1)) // another one
	step("the second one", time.Minute, "dad 0/14, kid 0/60, mum 1/10, others 0/17, a Pro plan is $0", "", "")
	h.now = time.Date(2026, 12, 26, 12, 1, 0, 0, time.UTC)
	step("the next week", 0, "dad 0/0, kid 0/0, mum 0/0, others 0/0, a Pro plan is $0", "", "")
}
