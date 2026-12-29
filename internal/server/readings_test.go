package server

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// said is what one answer of agy says about both kinds of windows: how much is left of them, and in
// how many hours they are reset, or 0 if they have not begun.
type said struct{ week, weekIn, five, fiveIn float64 }

// screen makes a report of what the screen of agy says about accounts, and asked one of "agy usage".
func (w *world) screen(x said, names ...string) api.Report { return w.tells("", x, names) }
func (w *world) asked(x said, names ...string) api.Report  { return w.tells("yes", x, names) }

func (w *world) tells(live string, x said, names []string) (rep api.Report) {
	for _, name := range names {
		rep.Accounts = append(rep.Accounts, api.Account{Key: key(name), Email: name + "***@gmail.com", Current: true})
		for i, b := range []string{"gemini-weekly", "gemini-5h"} {
			r := api.Reading{Acct: key(name), Bucket: b, Remaining: []float64{x.week, x.five}[i], At: w.now.Unix()}
			if in := []float64{x.weekIn, x.fiveIn}[i]; in != 0 {
				r.ResetAt = w.now.Unix() + int64(in*3600)
			}
			if live != "" {
				_, r.Window, _ = strings.Cut(b, "-")
			}
			rep.Quota = append(rep.Quota, r)
		}
	}
	return rep
}

// shows writes down what the panel says about a pool: both windows, what is known of the week, and
// whose readings do not go with it.
func (w *world) shows(name string) string {
	w.t.Helper()
	p := w.pools(w.admn, "").find(w.t, name)
	week, five, used, odd := p.gauge("gemini-weekly"), p.gauge("gemini-5h"), 0., ""
	for _, m := range week.Members {
		used += m.USD
	}
	in := func(g *gauge) string {
		if g.ResetAt == 0 {
			return "-"
		}
		return fmt.Sprintf("%.0fh", float64(g.ResetAt-w.now.Unix())/3600)
	}
	var list []struct {
		Name     string
		PoolName string `json:"pool_name"`
	}
	w.admn.ok("GET", "/api/admin/odd", "", &list)
	for _, a := range list {
		if a.PoolName == name {
			odd += " " + strings.TrimSuffix(a.Name, "***@gmail.com") + "?"
		}
	}
	return fmt.Sprintf("%.0f%% %s, %.0f%% %s, $%.0f%s", week.Remaining*100, in(week), five.Remaining*100, in(five), used, odd)
}

// The screen of agy first tells what it knew before a rest.
func TestReadingsFromBeforeARest(t *testing.T) {
	const right = "45% 96h, 70% 2h, $30"
	for _, x := range []struct {
		name     string
		old      said
		believed string // if agy still says so some minutes later
	}{
		{"the week before, which is over", said{.1, -72, .2, -70}, right},
		{"months ago", said{.1, -2000, .2, -2100}, right},
		{"this week, but yesterday", said{.8, 96, .2, -20}, right},
		{"this week, an hour ago", said{.55, 96, .9, 2}, "55% 96h, 90% 2h, $30"},
		{"before the window of five hours", said{.45, 96, 1, 0}, "45% 96h, 100% 2h, $30"},
		{"before the week", said{1, 0, 1, 0}, "100% 96h, 100% 2h, $30"}, // so that was not it, but a reset
		{"a week that Google has ended early", said{.3, 48, .7, 2}, "30% 48h, 70% 2h, $30"},
	} {
		w := newWorld(t)
		pc, laptop := w.device(0, "pc"), w.device(0, "laptop")
		start := w.now
		by := func(x said, at time.Time) said { // the same windows, seen from another time
			for _, in := range []*float64{&x.weekIn, &x.fiveIn} {
				if *in != 0 {
					*in += start.Sub(at).Hours()
				}
			}
			return x
		}
		w.now = start.Add(-time.Hour)
		laptop.send(w.screen(by(x.old, w.now), "main"))
		w.now = start
		c := w.call(1, "main", "gemini-4-neon", 10e6, 0) // $30
		c.TS = w.now.Add(-48 * time.Hour).Unix()
		rep := w.asked(said{.45, 96, .7, 2}, "main")
		rep.Usage = []api.Call{c}
		pc.send(rep)
		pool := w.pools(w.admn, "").Pools[0].ID
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", pool), `{"plan":"pro","name":"home"}`, nil)
		weeks := func() (out string) {
			w.s.db.QueryRow(`SELECT group_concat(reset_at||' '||at) FROM weeks`).Scan(&out)
			return
		}
		before := weeks()
		for _, y := range []struct {
			after time.Duration
			said
			want string
		}{
			{time.Minute, x.old, right}, {65 * time.Second, said{.45, 96, .7, 2}, right}, // and then the answer arrives
			{2 * time.Minute, x.old, right}, {18 * time.Minute, x.old, right}, // one screen, and then another
			{21 * time.Minute, x.old, right}, {23 * time.Minute, x.old, x.believed},
		} {
			w.now = start.Add(y.after)
			laptop.send(w.screen(by(y.said, w.now), "main"))
			var left int
			w.s.db.QueryRow(`SELECT count(*) FROM held`).Scan(&left)
			if got := w.shows("home"); got != y.want || y.want == right && weeks() != before || y.after == 65*time.Second && left > 0 {
				t.Errorf("%s, after %v: %s, want %s; %d held, %s", x.name, y.after, got, y.want, left, weeks())
			}
		}
	}
}

// What is left of a window can grow without anything being wrong: calls give back what was set aside
// for them, and Google sometimes resets a quota without changing when its windows end.
func TestReadingsThatGoUp(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	d.send(w.asked(said{.45, 96, .7, 2}, "main"))
	step := func(rep api.Report, want string) {
		t.Helper()
		w.now = w.now.Add(time.Second)
		if d.send(rep); w.shows("main***@gmail.com") != want+", $0" {
			t.Errorf("%s, want %s", w.shows("main***@gmail.com"), want)
		}
	}
	step(w.screen(said{.41, 96, .5, 2}, "main"), "41% 96h, 50% 2h")
	step(w.screen(said{.44, 96, .66, 2}, "main"), "44% 96h, 66% 2h") // not as much as it seemed
	step(w.screen(said{.40, 96, .5, 2}, "main"), "40% 96h, 50% 2h")
	step(w.screen(said{.44, 96, .66, 2}, "main"), "40% 96h, 50% 2h") // the call has failed, but this could as well be another screen after a rest
	step(w.screen(said{.43, 96, .61, 2}, "main"), "43% 96h, 61% 2h")
	step(w.screen(said{1, 0, 1, 0}, "main"), "43% 96h, 61% 2h") // Google was generous, or it is from last week
	step(w.screen(said{.98, 96, .95, 2}, "main"), "98% 96h, 95% 2h")
	step(w.asked(said{.44, 96, .66, 2}, "main"), "44% 96h, 66% 2h") // "agy usage" does not repeat anything
	step(w.asked(said{1, 0, 1, 0}, "main"), "100% 96h, 100% 2h")
	step(w.screen(said{1, 0, 1, 0}, "main"), "100% 96h, 100% 2h")
	step(w.asked(said{.97, 96, .9, 2}, "main"), "97% 96h, 90% 2h")
	step(w.asked(said{.6, 30, .5, 3}, "main"), "60% 30h, 50% 3h") // the account has another quota now
}

// A member of a pool that turns out to have another quota does not change what the pool shows. It
// takes an administrator to say what that means.
func TestReadingsOfAnotherQuota(t *testing.T) {
	type home struct {
		*world
		dad, mum *dev
	}
	setUp := func() home {
		w := newWorld(t)
		_, id := w.sub("mum", "")
		h := home{w, w.device(0, "pc"), w.device(id, "laptop")}
		h.dad.send(w.asked(said{.45, 96, .7, 2}, "dad"))
		h.mum.send(w.asked(said{.45, 96, .7, 2}, "mum"))
		v := w.pools(w.admn, "")
		into, from := v.find(t, "dad***@gmail.com").ID, v.find(t, "mum***@gmail.com").ID
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", from), fmt.Sprintf(`{"into":%d}`, into), nil)
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", into), `{"name":"home"}`, nil)
		w.now = w.now.Add(time.Second)
		return h
	}
	const right = "45% 96h, 70% 2h, $0"
	for _, x := range []struct {
		name  string
		other said
		alone string // what her own pool shows
	}{
		{"one that began before", said{.8, 60, .9, 1}, "80% 60h, 90% 1h, $0"},
		{"one that has just begun", said{.99, 167.9, .98, 4.9}, "99% 168h, 98% 5h, $0"},
	} {
		h := setUp()
		h.mum.send(h.asked(x.other, "mum"))
		if got := h.shows("home"); got != right+" mum?" {
			t.Errorf("%s: %s", x.name, got)
		}
		h.dad.send(h.screen(said{.44, 96, .69, 2}, "dad")) // life goes on
		if got := h.shows("home"); got != "44% 96h, 69% 2h, $0 mum?" {
			t.Errorf("%s, later: %s", x.name, got)
		}
		h.s.db.Exec(`UPDATE quota SET at=at+100 WHERE account_id=2`) // by an older version
		if got := h.shows("home"); strings.HasSuffix(got, "?") {
			t.Errorf("%s, after an older version: %s", x.name, got)
		}
		h.s.db.Exec(`UPDATE quota SET at=at-100 WHERE account_id=2`)
		h.admn.ok("PUT", "/api/admin/accounts/2", `{"pool":0}`, nil)
		if got, own := h.shows("home"), h.shows("mum***@gmail.com"); got != "44% 96h, 69% 2h, $0" || own != x.alone {
			t.Errorf("%s, on her own: %s and %s", x.name, got, own)
		}

		h = setUp()
		h.mum.send(h.asked(x.other, "mum"))
		h.admn.ok("PUT", "/api/admin/accounts/2", `{"shares":true}`, nil)
		if got := h.shows("home"); got != x.alone {
			t.Errorf("%s, but the quota of the pool: %s", x.name, got)
		}
		h.dad.send(h.asked(x.other, "dad"))
		if got := h.shows("home"); got != x.alone {
			t.Errorf("%s, and he says so too: %s", x.name, got)
		}

		// If the others say the same, nobody has to be asked: Google has reset it early.
		h = setUp()
		h.mum.send(h.asked(x.other, "mum"))
		h.now = h.now.Add(time.Second)
		h.dad.send(h.asked(x.other, "dad"))
		if got := h.shows("home"); got != x.alone {
			t.Errorf("%s for both of them: %s", x.name, got)
		}
	}

	// The screen tells it as well.
	h := setUp()
	if h.mum.send(h.screen(said{.8, 60, .9, 1}, "mum")); h.shows("home") != right+" mum?" {
		t.Error("on the screen:", h.shows("home"))
	}
	// Google resets the quota for everybody. That is no other quota.
	h = setUp()
	for i, x := range []struct {
		who  *dev
		rep  api.Report
		want string
	}{{h.mum, h.asked(said{1, 0, 1, 0}, "mum"), "100% 96h, 100% 2h, $0"}, {h.dad, h.asked(said{.98, 96, .9, 2}, "dad"), "98% 96h, 90% 2h, $0"}, {h.mum, h.screen(said{.97, 96, .8, 2}, "mum"), "97% 96h, 80% 2h, $0"}} {
		h.now = h.now.Add(time.Second)
		for j := range x.rep.Quota {
			x.rep.Quota[j].At = h.now.Unix()
		}
		if x.who.send(x.rep); h.shows("home") != x.want {
			t.Errorf("reset for everybody, %d: %s, want %s", i, h.shows("home"), x.want)
		}
	}
	// Until somebody uses it, that shows no more than that all is left. So nobody has to be asked if
	// new windows begin after all, or if she has a quota of her own, which was never used.
	h = setUp()
	h.mum.send(h.asked(said{1, 0, 1, 0}, "mum"))
	h.now = h.now.Add(time.Minute)
	if h.dad.send(h.screen(said{.99, 168, .98, 5}, "dad")); h.shows("home") != "99% 168h, 98% 5h, $0" {
		t.Error("new windows after a reset:", h.shows("home"))
	}
	h = setUp()
	h.mum.send(h.asked(said{1, 0, 1, 0}, "mum"))
	h.admn.ok("PUT", "/api/admin/accounts/2", `{"pool":0}`, nil)
	if got, own := h.shows("home"), h.shows("mum***@gmail.com"); got != right || own != "100% -, 100% -, $0" {
		t.Errorf("one that was never used: %s and %s", got, own)
	}
	for _, p := range h.pools(h.admn, "").Pools {
		if p.SameAs != 0 {
			t.Error("one that was never used seems to be shared:", p.Name)
		}
	}
	// What is over is not worth a question.
	h = setUp()
	h.mum.send(h.screen(said{.2, -30, .5, -40}, "mum"))
	if got := h.shows("home"); got != right {
		t.Error("from last week:", got)
	}
	// The next week of the pool begins like any other, no matter who tells about it.
	h.now = h.now.Add(100 * time.Hour)
	h.mum.send(h.screen(said{.97, 166, .9, 3}, "mum"))
	if got := h.shows("home"); got != "97% 166h, 90% 3h, $0" {
		t.Error("the next week:", got)
	}
	// Nobody is asked while only one of them is in use.
	h = setUp()
	h.now = h.now.Add(90 * time.Hour)
	h.mum.send(h.asked(said{.44, 6, .7, 2}, "mum"))
	h.now = h.now.Add(90 * time.Hour)
	h.mum.send(h.asked(said{.9, 100, .7, 2}, "mum"))
	h.now = h.now.Add(10 * time.Hour)
	if h.mum.send(h.asked(said{.99, 167, .9, 4}, "mum")); h.shows("home") != "99% 167h, 90% 4h, $0" {
		t.Error("the only one in use:", h.shows("home"))
	}
	// Sub-users are not asked.
	bob, _ := h.sub("bob", "")
	if code, _ := bob.do("GET", "/api/admin/odd", ""); code != 403 {
		t.Error(code)
	}
}

// Nobody is told about numbers from before a rest.
func TestOutdatedReadingsAreNotAnnounced(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	d := w.device(0, "pc")
	w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[30],"on_reset":true}`, nil)
	send := func(rep api.Report) string {
		w.now = w.now.Add(time.Second)
		d.send(rep)
		w.s.hooks.deliver(context.Background())
		return events(in.take())
	}
	send(w.asked(said{.2, 48, .1, 1}, "main"))
	send(w.asked(said{.45, 96, .7, 2}, "main")) // the week before has ended early
	if got := send(w.screen(said{.2, 48, .1, 1}, "main")); got != "" {
		t.Error("told:", got)
	}
	if got := send(w.screen(said{.25, 96, .7, 2}, "main")); got != "quota_low:gemini-weekly:30" {
		t.Errorf("not told: %q", got)
	}
}

// A quota is used on screens that stay open, on T3 Code, and on a phone that nobody hears of. Calls
// set more aside than they need, and now and then Google resets the quota. The panel never goes back
// in time, whatever a screen says first after a rest, what is new gets there, and nobody is asked.
func TestReadingsOverMonths(t *testing.T) {
	type quota struct{ week, five state }
	found := 0 // how often the panel had to know about a reset, and did
	for seed := range uint64(6) {
		r, w := rand.New(rand.NewPCG(seed, 5)), newWorld(t)
		w.s.db.Exec(`UPDATE sessions SET expires_at=1<<40`)
		names := []string{"dad", "mum"}[:1+seed%2]
		var devs []*dev
		for _, name := range names {
			devs = append(devs, w.device(0, name))
		}
		send := func(who int, live string, x quota) {
			rep := w.tells(live, said{1, 0, 1, 0}, names[who:who+1])
			rep.Quota[0].Remaining, rep.Quota[0].ResetAt, rep.Quota[1].Remaining, rep.Quota[1].ResetAt = x.week.left, x.week.reset, x.five.left, x.five.reset
			devs[who].send(rep)
		}

		// How it really is, and all that agy has ever been told about it.
		var answers []quota
		is := quota{state{left: 1}, state{left: 1}}
		ask := func() quota {
			x := is
			for i, s := range []*state{&is.week, &is.five} {
				if s.reset > 0 && s.reset <= w.now.Unix() {
					*s = state{left: 1}
				}
				o := []*state{&x.week, &x.five}[i]
				if *o, o.at = *s, w.now.Unix(); o.left == 1 {
					o.reset = 0 // agy says something else, but the client knows
				}
			}
			answers = append(answers, x)
			return x
		}
		use := func(share float64) {
			ask()
			for i, x := range []*state{&is.week, &is.five} {
				if x.reset == 0 {
					x.reset = w.now.Unix() + []int64{7 * 86400, 5 * 3600}[i]
				}
				x.left = max(0, x.left-share*[]float64{.2, 1}[i])
			}
		}
		for who := range names {
			send(who, "yes", ask())
		}
		if len(names) > 1 {
			v := w.pools(w.admn, "")
			w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", v.Pools[1].ID), fmt.Sprintf(`{"into":%d}`, v.Pools[0].ID), nil)
		}
		w.plan("dad***@gmail.com", "pro")
		shows := func(x quota) string { // by now; the panel knows more than agy when all is left
			for _, s := range []*state{&x.week, &x.five} {
				if s.left == 1 || s.reset <= w.now.Unix() {
					s.left, s.reset = max(s.left, map[bool]float64{true: 1}[s.reset > 0]), 0
				}
			}
			return fmt.Sprintf("%.6f until %d, %.6f until %d", x.week.left, x.week.reset, x.five.left, x.five.reset)
		}
		resets := 0
		knows := int64(0) // when the answer was given that the panel shows
		// When Google reset the quota, if that has not shown yet, when it showed the last time, or -1 if
		// that was not clear enough. What had been left until then, and when that week ends.
		reset, noticed, week, ends := int64(0), int64(0), 0., int64(0)
		five, proven := int64(0), int64(0) // five hours can go on when the week is over
		check := func(what string, now *quota) {
			t.Helper()
			p := w.pools(w.admn, "").Pools[0]
			a, b := p.gauge("gemini-weekly"), p.gauge("gemini-5h")
			defer func() {
				at, more := w.now.Unix(), a.Remaining-week
				if a.ResetAt != ends || ends == 0 { // another week, of which nobody knows how it was before
					if ends, noticed = a.ResetAt, 0; knows >= reset {
						reset = 0
					}
				}
				switch {
				case reset > 0 && knows >= reset:
					if reset = 0; noticed > 0 && at-noticed < 6*3600 {
						break // it is taken for the same one
					}
					if more > .42 || more > .13 && a.Remaining > .96 {
						noticed, five, proven = at, at, at
						if len(names) > 1 && a.Remaining == 1 { // one of them alone could mean a quota of their own
							proven = 1 << 40
						}
					} else if more > .08 {
						noticed = -1
					}
				case noticed > 0 && a.Remaining < 1 && proven > at:
					proven = at
				case noticed == 0 || at-proven >= 60 && noticed > 0:
					if noticed > 0 {
						found++
					}
					if a.RefilledAt != noticed || b.RefilledAt > 0 && b.RefilledAt != five {
						t.Fatalf("seed %d, %s: reset at %d and %d, not at %d", seed, what, a.RefilledAt, b.RefilledAt, noticed)
					}
				}
				week = a.Remaining
			}()
			got := shows(quota{state{left: a.Remaining, reset: a.ResetAt}, state{left: b.Remaining, reset: b.ResetAt}})
			i := len(answers) - 1
			for i >= 0 && shows(answers[i]) != got {
				i--
			}
			if i < 0 || answers[i].week.at < knows || len(p.Odd) > 0 {
				t.Fatalf("seed %d, %s: the panel shows %s, which is not from after %d; %d do not fit", seed, what, got, knows, len(p.Odd))
			}
			if knows = answers[i].week.at; now != nil && got != shows(*now) {
				t.Fatalf("seed %d, %s: the panel shows %s, not %s", seed, what, got, shows(*now))
			}
		}
		screens := make([]quota, len(names))
		for i := range screens {
			screens[i] = ask()
		}
		for step := range 300 {
			w.now = w.now.Add(time.Duration(60+r.Int64N([]int64{600, 7200, 86400, 2 * 86400}[r.IntN(4)])) * time.Second)
			who := r.IntN(len(names))
			switch r.IntN(8) {
			case 0: // on the phone
				use(r.Float64() * .15)
			case 1, 2, 3: // back at a screen, where an answer arrives after some seconds
				send(who, "", screens[who])
				check(fmt.Sprint(step, " first after a rest"), nil)
				w.now = w.now.Add(5 * time.Second)
				for i := range 4 {
					x := ask()
					send(who, "", x)
					if screens[who] = x; x.week.full() || x.five.full() { // that can also be from before
						check(fmt.Sprint(step, " with nothing used"), nil)
					} else {
						check(fmt.Sprint(step, " answer ", i), &x)
					}
					share := .01 + r.Float64()*.1
					if use(share); i%2 == 1 { // some of what was set aside for the last call comes back
						part := r.Float64() * share
						is.week.left, is.five.left = is.week.left+part*.2, is.five.left+part
					}
					w.now = w.now.Add(90 * time.Second)
				}
			case 4, 5, 6: // T3 Code, or the client is just curious
				if r.IntN(2) == 0 {
					use(r.Float64() * .15)
				}
				x := ask()
				send(who, "yes", x)
				check(fmt.Sprint(step, " asked"), &x)
			case 7:
				if r.IntN(4) == 0 {
					is.week.left, is.five.left = 1, 1
					if resets++; is.week.reset > w.now.Unix() {
						reset = w.now.Unix()
					}
				}
			}
		}
		if resets == 0 {
			t.Errorf("seed %d: no reset", seed)
		}
	}
	if t.Log(found); found == 0 {
		t.Error("no reset was found")
	}
}
