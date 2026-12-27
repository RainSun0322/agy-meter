package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// home is a family on one Pro plan, worth $100 of Gemini and $50 of the others a week. boss has
// two accounts in it and another one that shares nothing, bob has one of each kind.
type home struct {
	*world
	bob       *browser
	id        int64 // of bob
	his, hers *dev
	family    int64
	n         int
}

func newHome(t *testing.T) *home {
	h := &home{world: newWorld(t)}
	h.bob, h.id = h.sub("bob", "")
	h.hers, h.his = h.device(0, "pc"), h.device(h.id, "vps")
	h.report(.5)
	for _, name := range []string{"mum", "kid"} {
		h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.pool(name)), fmt.Sprintf(`{"into":%d}`, h.pool("dad")), nil)
	}
	h.family = h.pool("dad")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.family), `{"name":"family","plan":"pro"}`, nil)
	for _, name := range []string{"own", "solo"} {
		h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.pool(name)), `{"plan":"pro"}`, nil)
	}
	h.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":100,"3p-weekly":50}}`, nil)
	return h
}

// report sends readings of all accounts. The weeks of the family end after three days.
func (h *home) report(left float64, calls ...api.Call) {
	h.t.Helper()
	send := func(d *dev, names ...string) {
		rep := api.Report{}
		for _, name := range names {
			rep.Accounts = append(rep.Accounts, api.Account{Key: key(name), Email: name + "***@gmail.com", Current: true})
			reset := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
			for reset.Before(h.now) {
				reset = reset.Add(7 * 24 * time.Hour)
			}
			if name == "own" || name == "solo" {
				reset = reset.Add(-time.Duration(len(name)) * time.Hour)
			}
			for _, b := range []string{"gemini-weekly", "3p-weekly"} {
				rep.Quota = append(rep.Quota, api.Reading{Acct: key(name), Bucket: b, Window: "weekly", Remaining: left, ResetAt: reset.Unix(), At: h.now.Unix()})
			}
			for _, c := range calls {
				if c.Acct == key(name) {
					rep.Usage = append(rep.Usage, c)
				}
			}
		}
		if code, _ := d.send(rep); code != 200 {
			h.t.Fatal(code)
		}
	}
	send(h.hers, "dad", "mum", "own")
	send(h.his, "kid", "solo")
}

// spend is a call that costs so many dollars.
func (h *home) spend(name, model string, usd float64) api.Call {
	h.n++
	perMillion := map[string]float64{"gemini-4-neon": 3, "claude-opus-5-5": 4}[model]
	return h.call(h.n, name, model, int64(usd/perMillion*1e6+.5), 0)
}

func (h *home) pool(name string) int64 {
	h.t.Helper()
	return h.pools(h.admn, "").find(h.t, name+"***@gmail.com").ID
}

func (h *home) limit(pool int64, body string) {
	h.t.Helper()
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", pool), `{"limits":`+body+`}`, nil)
}

// told writes down limits as "pool/user/family used/limit!", with the mark for those exceeded.
func told(list []*limited) string {
	var out []string
	for _, l := range list {
		out = append(out, fmt.Sprintf("%s/%s/%s %.4g/%g%s", strings.TrimSuffix(l.PoolName, "***@gmail.com"), l.Name, l.Family, l.Used*100, l.Limit, map[bool]string{true: "!"}[l.Over]))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (h *home) alerts(b *browser, query string) string {
	h.t.Helper()
	var list []*limited
	b.ok("GET", "/api/alerts"+query, "", &list)
	return told(list)
}

func TestLimits(t *testing.T) {
	h := newHome(t)
	const neon, opus = "gemini-4-neon", "claude-opus-5-5"
	known := func(b *browser) string { return told(h.pools(b, "").Limits) }
	want := func(when, limits, alerts string) {
		t.Helper()
		if got := known(h.admn); got != limits {
			t.Errorf("%s: limits %q, want %q", when, got, limits)
		}
		if got := h.alerts(h.admn, ""); got != alerts {
			t.Errorf("%s: alerts %q, want %q", when, got, alerts)
		}
	}
	h.report(.5, h.spend("dad", neon, 12), h.spend("mum", neon, 9), h.spend("own", neon, 90), h.spend("kid", neon, 30), h.spend("kid", opus, 10), h.spend("solo", neon, 95))
	want("without limits", "", "")

	h.limit(h.family, fmt.Sprintf(`{"1":{"gemini-weekly":21,"3p-weekly":5},"%d":{"gemini-weekly":29.5,"3p-weekly":20}}`, h.id))
	// The accounts of boss count together, and those outside the family do not count.
	want("at the limit", "family/bob/3p 20/20 family/bob/gemini 30/29.5! family/boss/3p 0/5 family/boss/gemini 21/21", "family/bob/gemini 30/29.5!")
	h.report(.5, h.spend("mum", neon, .3))
	want("over it", "family/bob/3p 20/20 family/bob/gemini 30/29.5! family/boss/3p 0/5 family/boss/gemini 21.3/21!", "family/bob/gemini 30/29.5! family/boss/gemini 21.3/21!")
	if got, own := known(h.bob), h.alerts(h.bob, ""); got != "family/bob/3p 20/20 family/bob/gemini 30/29.5!" || own != "family/bob/gemini 30/29.5!" {
		t.Errorf("bob is told %q and %q", got, own)
	}
	// The numbers are those of the page.
	p := h.pools(h.admn, "").find(t, "family")
	sum := 0.
	for _, m := range p.gauge("gemini-weekly").Members {
		if m.Name != "kid***@gmail.com" {
			sum += m.Share
		}
	}
	if !near(sum, .213) {
		t.Errorf("the page shows %g", sum)
	}

	// Only what is named changes.
	h.limit(h.family, fmt.Sprintf(`{"1":{"gemini-weekly":null},"%d":{"gemini-weekly":30}}`, h.id))
	want("changed", "family/bob/3p 20/20 family/bob/gemini 30/30 family/boss/3p 0/5", "")
	h.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"claude-opus-5-5":1.5}}`, nil)
	want("another factor", "family/bob/3p 30/20! family/bob/gemini 30/30 family/boss/3p 0/5", "family/bob/3p 30/20!")
	h.limit(h.family, `{"1":{"3p-weekly":0}}`)
	want("nothing used of nothing allowed", "family/bob/3p 30/20! family/bob/gemini 30/30 family/boss/3p 0/0", "family/bob/3p 30/20!")
	h.report(.5, h.spend("dad", opus, .1))
	want("something used of nothing allowed", "family/bob/3p 30/20! family/bob/gemini 30/30 family/boss/3p 0.3/0!", "family/bob/3p 30/20! family/boss/3p 0.3/0!")

	// Nobody can say how much of an unknown quota was used.
	h.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":100}}`, nil)
	want("no baseline", "family/bob/3p 0/20 family/bob/gemini 30/30 family/boss/3p 0/0", "")
	h.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":80,"3p-weekly":50}}`, nil)
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.family), `{"plan":""}`, nil)
	want("no plan", "family/bob/3p 0/20 family/bob/gemini 0/30 family/boss/3p 0/0", "")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.family), `{"plan":"pro"}`, nil)
	want("another baseline", "family/bob/3p 30/20! family/bob/gemini 37.5/30! family/boss/3p 0.3/0!", "family/bob/3p 30/20! family/bob/gemini 37.5/30! family/boss/3p 0.3/0!")

	// A new week starts from nothing, but only once agy says that there is one.
	h.now = time.Date(2026, 12, 26, 12, 1, 0, 0, time.UTC)
	want("the week is over", "family/bob/3p 0/20 family/bob/gemini 0/30 family/boss/3p 0/0", "")
	h.his.send(api.Report{Accounts: []api.Account{{Key: key("kid"), Email: "kid***@gmail.com", Current: true}}, Usage: []api.Call{h.spend("kid", opus, .5)}})
	want("without a reading of the next one", "family/bob/3p 1.5/20 family/bob/gemini 0/30 family/boss/3p 0/0", "")
	h.report(.99, h.spend("kid", neon, 24.8))
	want("the next week", "family/bob/3p 1.5/20 family/bob/gemini 31/30! family/boss/3p 0/0", "family/bob/gemini 31/30!")

	for _, body := range []string{`{"1":{"gemini-weekly":-1}}`, `{"1":{"gemini-weekly":100.1}}`, `{"1":{"gemini-5h":5}}`, `{"1":{"weekly":5}}`, `{"1":5}`, `{"x":{"gemini-weekly":5}}`} {
		if code, _ := h.admn.do("PUT", fmt.Sprintf("/api/admin/pools/%d", h.family), `{"limits":`+body+`}`); code != 400 {
			t.Errorf("%s: %d", body, code)
		}
	}
	for pool, body := range map[int64]string{h.pool("own"): fmt.Sprintf(`{"%d":{"gemini-weekly":5}}`, h.id), 99: `{"1":{"gemini-weekly":5}}`, h.family: `{"77":{"gemini-weekly":5}}`} {
		if code, _ := h.admn.do("PUT", fmt.Sprintf("/api/admin/pools/%d", pool), `{"limits":`+body+`}`); code != 404 {
			t.Errorf("a limit for somebody without an account there, %d %s: %d", pool, body, code)
		}
	}
	if code, _ := h.bob.do("PUT", fmt.Sprintf("/api/admin/pools/%d", h.family), `{"limits":{}}`); code != 403 {
		t.Error("a sub-user changed limits:", code)
	}
	want("nothing of this was accepted", "family/bob/3p 1.5/20 family/bob/gemini 31/30! family/boss/3p 0/0", "family/bob/gemini 31/30!")
}

// Pools can be merged, split up and lose their users.
func TestLimitsFollowThePools(t *testing.T) {
	h := newHome(t)
	h.report(.5, h.spend("kid", "gemini-4-neon", 30), h.spend("solo", "gemini-4-neon", 95))
	known := func() string { return told(h.pools(h.admn, "").Limits) }
	solo := h.pool("solo")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":40}}`, h.id))
	h.limit(solo, fmt.Sprintf(`{"%d":{"gemini-weekly":50,"3p-weekly":60}}`, h.id))
	if got := known(); got != "family/bob/gemini 30/40 solo/bob/3p 0/60 solo/bob/gemini 95/50!" {
		t.Error(got)
	}
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", solo), fmt.Sprintf(`{"into":%d}`, h.family), nil)
	if got := known(); got != "family/bob/3p 0/60 family/bob/gemini 125/40!" {
		t.Error("merged:", got)
	}
	var as []account
	h.admn.ok("GET", "/api/accounts", "", &as)
	move := func(name string, pool int64) {
		i := slices.IndexFunc(as, func(a account) bool { return a.Name == name+"***@gmail.com" })
		h.admn.ok("PUT", fmt.Sprintf("/api/admin/accounts/%d", as[i].ID), fmt.Sprintf(`{"pool":%d}`, pool), nil)
	}
	move("solo", 0)
	if got := known(); got != "family/bob/3p 0/60 family/bob/gemini 30/40" {
		t.Error("split up:", got)
	}
	move("kid", 0) // he has nothing in the family any more
	if got := known(); got != "" {
		t.Error("nobody is left to limit:", got)
	}
	move("kid", h.family)
	if got := known(); got != "" {
		t.Error("a limit came back:", got)
	}
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":40}}`, h.id))
	left := func() (n int) { h.s.db.QueryRow(`SELECT count(*) FROM limits`).Scan(&n); return }
	mac := h.device(0, "mac") // the only one that knows a third account of boss
	mac.send(api.Report{Accounts: []api.Account{{Key: key("aunt"), Email: "aunt***@gmail.com", Current: true}}, Quota: []api.Reading{
		{Acct: key("aunt"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: h.now.Add(time.Hour).Unix(), At: h.now.Unix()}}})
	kids := h.pool("solo")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.pool("aunt")), fmt.Sprintf(`{"into":%d}`, kids), nil)
	h.limit(kids, `{"1":{"gemini-weekly":10}}`)
	if got := known(); got != "family/bob/gemini 30/40 solo/boss/gemini 0/10" {
		t.Error("another one:", got)
	}
	var ds []deviceView
	h.admn.ok("GET", "/api/devices", "", &ds)
	for _, query := range []string{"", "?data=1"} {
		h.admn.ok("DELETE", fmt.Sprintf("/api/admin/devices/%d%s", ds[2].ID, query), "", nil)
	}
	if got := known(); got != "family/bob/gemini 30/40" || left() != 1 {
		t.Error("without the only device of an account:", got, left())
	}
	h.admn.ok("DELETE", fmt.Sprintf("/api/admin/users/%d", h.id), "", nil)
	if left() != 0 || known() != "" {
		t.Error("limits of a deleted user:", left())
	}
}

// Up to 0.2.5 accounts moved without their limits.
func TestLimitsAfterAnOlderVersion(t *testing.T) {
	h := newHome(t)
	solo := h.pool("solo")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":40},"1":{"gemini-weekly":50}}`, h.id))
	h.limit(solo, fmt.Sprintf(`{"%d":{"gemini-weekly":60}}`, h.id))
	h.s.db.Exec(`UPDATE accounts SET pool_id=? WHERE email LIKE 'kid%'`, solo)
	if err := h.s.migrate(); err != nil { // as at every start
		t.Fatal(err)
	}
	if got := told(h.pools(h.admn, "").Limits); got != "family/boss/gemini 0/50 solo/bob/gemini 0/60" {
		t.Error(got)
	}
}

// Whoever may not see their usage and quota is not told how much of it they used.
func TestWhoKnowsLimits(t *testing.T) {
	h := newHome(t)
	h.report(.5, h.spend("dad", "gemini-4-neon", 12), h.spend("kid", "gemini-4-neon", 30))
	h.limit(h.family, fmt.Sprintf(`{"1":{"gemini-weekly":10},"%d":{"gemini-weekly":10}}`, h.id))
	for scopes, want := range map[string]string{
		"own=uqad": "family/bob/gemini 30/10!", "own=uq": "family/bob/gemini 30/10!", "own=uq all=uqad": "family/bob/gemini 30/10!", "group=uq": "family/bob/gemini 30/10!", "all=uq": "family/bob/gemini 30/10!",
		"own=u": "", "own=q": "", "own=uad family=uq": "", "own=u family=q": "", "family=uq": "", "": "",
	} {
		h.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", h.id), "{"+see(scopes)+"}", nil)
		if got := h.alerts(h.bob, ""); got != want {
			t.Errorf("%q: bob is told %q, want %q", scopes, got, want)
		}
		if got := h.alerts(h.admn, fmt.Sprintf("?as=%d", h.id)); got != want {
			t.Errorf("%q: the preview tells %q, want %q", scopes, got, want)
		}
		v, _ := h.s.viewer(context.Background(), h.id)
		if list, err := h.s.limitsOf(context.Background(), v); err != nil || told(list) != want {
			t.Errorf("%q: his webhooks are told %q, %v", scopes, told(list), err)
		}
		if code, text := h.bob.do("GET", "/api/pools", ""); code == 200 {
			var v poolView
			json.Unmarshal([]byte(text), &v)
			if got := told(v.Limits); got != want {
				t.Errorf("%q: the page tells %q", scopes, got)
			}
			for _, p := range v.Pools {
				for _, q := range p.People {
					if q.Owner != "" || q.User != 0 && q.User != h.id {
						t.Errorf("%q: %+v", scopes, q)
					}
				}
			}
		}
	}
	// The administrator sees everybody, whatever the page is narrowed to.
	for _, query := range []string{"", "?user=1", fmt.Sprintf("?user=%d", h.id), "?group=1"} {
		if got := h.alerts(h.admn, query); got != "family/bob/gemini 30/10! family/boss/gemini 12/10!" {
			t.Errorf("%q: %q", query, got)
		}
	}
	if code, _ := h.browser().do("GET", "/api/alerts", ""); code != 401 {
		t.Error("alerts without signing in:", code)
	}
}

func TestLimitWebhooks(t *testing.T) {
	h, his, hers := newHome(t), newInbox(t), newInbox(t)
	h.s.hooks.public = h.s.hooks.any // the test inboxes are on this machine
	const neon, opus = "gemini-4-neon", "claude-opus-5-5"
	add := func(b *browser, in *inbox, rest string) string {
		var x struct{ ID int64 }
		b.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`",`+rest+`}`, &x)
		return fmt.Sprintf("/api/webhooks/%d", x.ID)
	}
	got := func(in *inbox) string {
		var out []string
		for _, text := range in.take() {
			var m message
			_, body, _ := strings.Cut(text, " ")
			json.Unmarshal([]byte(body), &m)
			out = append(out, fmt.Sprintf("%s:%s:%s:%.4g/%g", m.Event, m.User, m.Bucket, m.Used*100, m.Limit))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	step := func(when, wantHers, wantHis string) {
		t.Helper()
		h.s.hooks.deliver(context.Background())
		if a, b := got(hers), got(his); a != "" || b != "" { // it takes too long to judge with every report
			t.Errorf("%s: already told: %q, %q", when, a, b)
		}
		h.now = h.now.Add(time.Minute)
		h.s.hooks.evaluate(context.Background(), true)
		h.s.hooks.deliver(context.Background())
		if a, b := got(hers), got(his); a != wantHers || b != wantHis {
			t.Errorf("%s: boss gets %q, want %q; bob gets %q, want %q", when, a, wantHers, b, wantHis)
		}
	}
	all := add(h.admn, hers, `"thresholds":[],"on_limit":true`) // the only thing it is for
	mine := add(h.bob, his, `"thresholds":[5],"on_limit":true`)
	h.report(.5, h.spend("dad", neon, 12), h.spend("kid", neon, 30), h.spend("kid", opus, 10))
	step("without limits", "", "")
	h.limit(h.family, fmt.Sprintf(`{"1":{"gemini-weekly":15},"%d":{"gemini-weekly":25,"3p-weekly":30}}`, h.id))
	step("bob is over his", "limit_exceeded:bob:gemini-weekly:30/25", "limit_exceeded:bob:gemini-weekly:30/25")
	h.report(.5, h.spend("kid", neon, 3))
	step("and uses more", "", "")
	h.report(.5, h.spend("mum", neon, 6)) // usage is enough, there is no new reading of the quota
	step("boss, too", "limit_exceeded:boss:gemini-weekly:18/15", "")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":20}}`, h.id))
	step("lowered", "", "")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":32}}`, h.id))
	step("raised, but not enough", "", "")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":36}}`, h.id))
	step("raised", "", "")
	h.report(.5, h.spend("kid", neon, 6))
	step("over the new one", "limit_exceeded:bob:gemini-weekly:39/36", "limit_exceeded:bob:gemini-weekly:39/36")
	h.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":200,"3p-weekly":50}}`, nil)
	step("the week is worth more", "", "")
	h.report(.5, h.spend("kid", neon, 36))
	step("over it for real", "limit_exceeded:bob:gemini-weekly:37.5/36", "limit_exceeded:bob:gemini-weekly:37.5/36")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":null}}`, h.id))
	step("no limit", "", "")
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":36}}`, h.id))
	step("a new one", "limit_exceeded:bob:gemini-weekly:37.5/36", "limit_exceeded:bob:gemini-weekly:37.5/36")
	h.limit(h.family, `{"1":{"gemini-weekly":7}}`)
	step("lowered below what was used", "limit_exceeded:boss:gemini-weekly:9/7", "")

	// Only what a webhook is about.
	h.admn.ok("PUT", all, `{"buckets":["3p-weekly","gemini-5h"]}`, nil)
	h.bob.ok("PUT", mine, `{"on_limit":false}`, nil)
	h.report(.5, h.spend("kid", opus, 6))
	step("another window", "limit_exceeded:bob:3p-weekly:32/30", "")
	h.admn.ok("PUT", all, fmt.Sprintf(`{"buckets":[],"pools":[%d]}`, h.pool("own")), nil)
	step("another pool", "", "")
	saved := func(when string, b *browser, path, body string, in *inbox, want string) { // tells at once
		t.Helper()
		b.ok("PUT", path, body, nil)
		h.s.hooks.deliver(context.Background())
		if text := got(in); text != want {
			t.Errorf("%s: %q, want %q", when, text, want)
		}
	}
	saved("everything again", h.admn, all, `{"pools":[]}`, hers, "limit_exceeded:bob:3p-weekly:32/30 limit_exceeded:bob:gemini-weekly:37.5/36 limit_exceeded:boss:gemini-weekly:9/7")
	saved("bob wants it again", h.bob, mine, `{"on_limit":true}`, his, "limit_exceeded:bob:3p-weekly:32/30 limit_exceeded:bob:gemini-weekly:37.5/36")
	step("nothing new", "", "")

	// The right to see it can be taken away, and given back.
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", h.id), "{"+see("own=q")+"}", nil)
	saved("no right to see the usage", h.bob, mine, `{"name":"again"}`, his, "")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", h.id), "{"+see("own=uq")+"}", nil)
	step("allowed again", "", "limit_exceeded:bob:3p-weekly:32/30 limit_exceeded:bob:gemini-weekly:37.5/36")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", h.id), `{"active":false}`, nil)
	h.s.db.Exec(`DELETE FROM limit_state`)
	step("switched off", "limit_exceeded:bob:3p-weekly:32/30 limit_exceeded:bob:gemini-weekly:37.5/36 limit_exceeded:boss:gemini-weekly:9/7", "")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", h.id), `{"active":true}`, nil)
	step("and on", "", "limit_exceeded:bob:3p-weekly:32/30 limit_exceeded:bob:gemini-weekly:37.5/36")

	var hs []webhook
	if h.admn.ok("GET", "/api/webhooks", "", &hs); len(hs) != 1 || !hs[0].OnLimit || len(hs[0].Thresholds) != 0 {
		t.Errorf("%+v", hs)
	}
	// Those from before 0.2.6 go on as they were.
	h.s.db.Exec(`DELETE FROM webhook_limits`)
	h.s.db.Exec(`DELETE FROM limit_state`)
	step("old webhooks", "", "")
	for _, b := range []string{`"thresholds":[]`, `"thresholds":[],"on_limit":false`, `"thresholds":[],"on_limit":true,"buckets":["gemini-5h"]`, `"thresholds":[100]`} {
		if code, _ := h.admn.do("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"https://x",`+b+`}`); code != 400 {
			t.Errorf("%s: %d", b, code)
		}
	}
}

// Whatever is used after a week has ended belongs to the next one, although nobody knows yet when
// that ends.
func TestLimitsInANewWeek(t *testing.T) {
	h, in := newHome(t), newInbox(t)
	h.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[],"on_limit":true}`, nil)
	step := func(when, alerts string, messages int) (text string) {
		t.Helper()
		h.now = h.now.Add(time.Minute)
		h.s.hooks.evaluate(context.Background(), true)
		h.s.hooks.deliver(context.Background())
		n := in.take()
		if got := h.alerts(h.admn, ""); got != alerts || len(n) != messages {
			t.Errorf("%s: %q, want %q, and %d messages, want %d: %v", when, got, alerts, len(n), messages, n)
		}
		return strings.Join(n, "")
	}
	usage := func(usd float64) { // comes without a reading
		h.his.send(api.Report{Accounts: []api.Account{{Key: key("kid"), Email: "kid***@gmail.com", Current: true}}, Usage: []api.Call{h.spend("kid", "gemini-4-neon", usd)}})
	}
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":30}}`, h.id))
	h.report(.5, h.spend("kid", "gemini-4-neon", 33))
	step("the first week", "family/bob/gemini 33/30!", 1)
	h.now = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	step("it is over", "", 0)
	h.now = h.now.Add(50 * time.Hour)
	usage(29)
	step("used, but not known since when", "", 0)
	usage(3)
	if text := step("too much", "family/bob/gemini 32/30!", 1); strings.Contains(text, "重置") || strings.Contains(text, "reset_at") {
		t.Error("nobody can know the reset time yet:", text)
	}
	if v := h.pools(h.admn, "").Limits; len(v) != 1 || v[0].ResetAt != 0 {
		t.Errorf("%+v", v)
	}
	reading := func(began time.Time) {
		h.his.send(api.Report{Accounts: []api.Account{{Key: key("kid"), Email: "kid***@gmail.com", Current: true}},
			Quota: []api.Reading{{Acct: key("kid"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .6, ResetAt: began.Add(7 * 24 * time.Hour).Unix(), At: h.now.Unix()}}})
	}
	reading(h.now.Add(-5 * time.Minute))
	step("the reading of the same week", "family/bob/gemini 32/30!", 0)
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":40}}`, h.id))
	step("raised", "", 0)
	usage(9)
	if text := step("over that as well", "family/bob/gemini 41/40!", 1); !strings.Contains(text, "额度将在 6 天 23 小时后重置") {
		t.Error(text)
	}
	h.now = h.now.Add(15 * 24 * time.Hour)
	usage(99)
	step("nobody knows how many weeks have passed", "", 0)
	reading(h.now.Add(-5 * time.Minute))
	step("a third week", "family/bob/gemini 99/40!", 1)
}

// Accounts can be moved in two ways, and what belongs to them comes along.
func TestWebhooksFollowThePools(t *testing.T) {
	for _, way := range []string{"merged", "moved"} {
		h, his, hers := newHome(t), newInbox(t), newInbox(t)
		h.s.hooks.public = h.s.hooks.any
		solo := h.pool("solo")
		h.report(.5, h.spend("solo", "gemini-4-neon", 60))
		h.limit(solo, fmt.Sprintf(`{"%d":{"gemini-weekly":50}}`, h.id))
		h.bob.ok("POST", "/api/webhooks", fmt.Sprintf(`{"name":"h","kind":"json","url":"%s","thresholds":[55],"on_limit":true,"pools":[%d]}`, his.url, solo), nil)
		h.admn.ok("POST", "/api/webhooks", fmt.Sprintf(`{"name":"h","kind":"json","url":"%s","thresholds":[],"on_limit":true,"pools":[%d,%d]}`, hers.url, h.family, solo), nil)
		h.s.hooks.deliver(context.Background())
		if got := events(his.take()); got != "limit_exceeded:gemini-weekly:0 quota_low:gemini-weekly:55 quota_low:3p-weekly:55" {
			t.Errorf("%s: %s", way, got)
		}
		if got := events(hers.take()); got != "limit_exceeded:gemini-weekly:0" {
			t.Errorf("%s: %s", way, got)
		}
		if way == "merged" {
			h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", solo), fmt.Sprintf(`{"into":%d}`, h.family), nil)
		} else {
			var as []account
			h.admn.ok("GET", "/api/accounts", "", &as)
			i := slices.IndexFunc(as, func(a account) bool { return a.Name == "solo***@gmail.com" })
			h.admn.ok("PUT", fmt.Sprintf("/api/admin/accounts/%d", as[i].ID), fmt.Sprintf(`{"pool":%d}`, h.family), nil)
		}
		if got := told(h.pools(h.admn, "").Limits); got != "family/bob/gemini 60/50!" {
			t.Errorf("%s: %q", way, got)
		}
		var hs []webhook
		h.bob.ok("GET", "/api/webhooks", "", &hs)
		if !slices.Equal(hs[0].Pools, []int64{h.family}) {
			t.Errorf("%s: his webhook is for %v", way, hs[0].Pools)
		}
		h.admn.ok("GET", "/api/webhooks", "", &hs)
		if !slices.Equal(hs[0].Pools, []int64{h.family}) {
			t.Errorf("%s: hers is for %v", way, hs[0].Pools)
		}
		h.now = h.now.Add(time.Minute)
		h.s.hooks.evaluate(context.Background(), true)
		h.s.hooks.deliver(context.Background())
		if a, b := events(his.take()), events(hers.take()); strings.Contains(a+b, "limit") {
			t.Errorf("%s: told once more: %q, %q", way, a, b)
		}
		var as []account
		h.admn.ok("GET", "/api/accounts", "", &as)
		i := slices.IndexFunc(as, func(a account) bool { return a.Name == "mum***@gmail.com" })
		h.admn.ok("PUT", fmt.Sprintf("/api/admin/accounts/%d", as[i].ID), fmt.Sprintf(`{"pool":%d}`, h.pool("own")), nil)
		if h.admn.ok("GET", "/api/webhooks", "", &hs); !slices.Equal(hs[0].Pools, []int64{h.family}) {
			t.Errorf("%s: only one account has left, but hers is for %v now", way, hs[0].Pools)
		}
	}
}

func TestBeyondALimit(t *testing.T) {
	for _, x := range []struct {
		share, limit float64
		want         string
	}{{.324, 27.5, "32.4%"}, {.3, 20, "30%"}, {.2003, 20, "20.03%"}, {.20049, 20, "20.05%"}, {.200004, 20, "20.0004%"}, {.09963, 9.96, "10%"}, {.09943, 9.942, "9.943%"}, {.000004, 0, "0.0004%"}, {1.25, 100, "125%"}, {.2 + 1e-9, 20, "20%"}} {
		if got := beyond(x.share, x.limit); got != x.want {
			t.Errorf("%g over %g: %s, want %s", x.share, x.limit, got, x.want)
		}
	}
}

func TestLimitMessage(t *testing.T) {
	h, in := newHome(t), newInbox(t)
	h.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[],"on_limit":true}`, nil)
	h.report(.53, h.spend("kid", "gemini-4-neon", 32.4))
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":27.5}}`, h.id))
	h.s.hooks.evaluate(context.Background(), true)
	h.s.hooks.deliver(context.Background())
	got := in.take()
	if len(got) != 1 {
		t.Fatal(got)
	}
	for _, want := range []string{`"title":"超出周额度上限：bob"`, `"text":"bob已使用「family」Gemini 每周额度的 32.4%，超过了 27.5% 的上限。额度将在 3 天 0 小时后重置（12月26日 20:00）。"`,
		`"pool":"family"`, `"bucket":"gemini-weekly"`, `"remaining":0.53,"user":"bob","used":0.324,"limit":27.5,"reset_at":"2026-12-26T12:00:00Z"`} {
		if !strings.Contains(got[0], want) {
			t.Errorf("no %s in %s", want, got[0])
		}
	}
}

// A message about a limit takes the right to see the usage, too.
func TestLimitMessagesThatWait(t *testing.T) {
	h, in := newHome(t), newInbox(t)
	h.s.hooks.public = h.s.hooks.any
	h.limit(h.family, fmt.Sprintf(`{"%d":{"gemini-weekly":20}}`, h.id))
	h.bob.ok("POST", "/api/webhooks", fmt.Sprintf(`{"name":"h","kind":"json","url":"%s","thresholds":[55],"on_limit":true,"pools":[%d],"buckets":["gemini-weekly"]}`, in.url, h.family), nil)
	in.status = 503
	h.s.hooks.deliver(context.Background())
	h.report(.5, h.spend("kid", "gemini-4-neon", 30))
	h.s.hooks.evaluate(context.Background(), true)
	h.s.hooks.deliver(context.Background())
	if got := events(in.take()); got != "quota_low:gemini-weekly:55 limit_exceeded:gemini-weekly:0" {
		t.Fatal(got)
	}
	in.status = 200
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", h.id), "{"+see("own=qad")+"}", nil)
	h.now = h.now.Add(2 * time.Minute)
	h.s.hooks.deliver(context.Background())
	if got := events(in.take()); got != "quota_low:gemini-weekly:55" {
		t.Error(got)
	}
}
