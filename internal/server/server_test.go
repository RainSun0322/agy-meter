package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/api"
)

type world struct {
	t    *testing.T
	s    *Server
	url  string
	now  time.Time
	admn *browser
}

func newWorld(t *testing.T) *world {
	t.Helper()
	proxies, _ := ParseTrusted("127.0.0.1")
	s, err := Open(Config{Data: t.TempDir(), Trusted: proxies, Log: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, s: s, now: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
	s.now = func() time.Time { return w.now }
	putSetting(context.Background(), s.db, "timezone", "Asia/Shanghai")
	h := httptest.NewServer(s.Handler())
	t.Cleanup(func() { h.Close(); s.Close() })
	w.url = h.URL
	token, err := s.Bootstrap(context.Background())
	if err != nil || token == "" {
		t.Fatal("bootstrap", err)
	}
	w.admn = w.browser()
	w.admn.ok("POST", "/api/link", `{"token":"`+token+`","username":"boss","password":"correct horse"}`, nil)
	return w
}

type browser struct {
	w *world
	c *http.Client
}

func (w *world) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{w, &http.Client{Jar: jar}}
}

func (b *browser) do(method, path, body string) (int, string) {
	b.w.t.Helper()
	req, _ := http.NewRequest(method, b.w.url+path, strings.NewReader(body))
	res, err := b.c.Do(req)
	if err != nil {
		b.w.t.Fatal(err)
	}
	defer res.Body.Close()
	x, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(x)
}

func (b *browser) ok(method, path, body string, out any) {
	b.w.t.Helper()
	code, text := b.do(method, path, body)
	if code != 200 {
		b.w.t.Fatalf("%s %s: %d %s", method, path, code, text)
	}
	if out != nil {
		reflect.ValueOf(out).Elem().SetZero() // decoding into a used slice keeps old members
		if err := json.Unmarshal([]byte(text), out); err != nil {
			b.w.t.Fatalf("%s: %v in %s", path, err, text)
		}
	}
}

// sub creates a sub-user and signs it in.
func (w *world) sub(name, perms string) (*browser, int64) {
	w.t.Helper()
	var u struct{ ID int64 }
	w.admn.ok("POST", "/api/admin/users", `{"username":"`+name+`"`+perms+`}`, &u)
	var l struct{ URL string }
	w.admn.ok("POST", fmt.Sprintf("/api/admin/users/%d/link", u.ID), "", &l)
	_, token, _ := strings.Cut(l.URL, "#link=")
	b := w.browser()
	b.ok("POST", "/api/link", `{"token":"`+token+`","password":"a long password"}`, nil)
	return b, u.ID
}

type dev struct {
	w     *world
	token string
	name  string
}

func (w *world) device(owner int64, name string) *dev {
	w.t.Helper()
	path := "/api/deploy"
	if owner != 0 {
		path = fmt.Sprintf("/api/admin/users/%d/deploy", owner)
	}
	var c struct{ Code string }
	w.admn.ok("POST", path, "", &c)
	d, code, text := w.enroll(c.Code, name)
	if code != 200 {
		w.t.Fatal(code, text)
	}
	return d
}

func (w *world) enroll(code, name string) (*dev, int, string) {
	b, _ := json.Marshal(api.EnrollRequest{Code: code, Name: name, OS: "linux", Arch: "amd64", Version: "1"})
	res, err := http.Post(w.url+"/v1/enroll", "application/json", bytes.NewReader(b))
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	x, _ := io.ReadAll(res.Body)
	var r api.EnrollReply
	json.Unmarshal(x, &r)
	return &dev{w, r.Token, r.Device}, res.StatusCode, string(x)
}

func (d *dev) send(rep api.Report) (int, api.Reply) {
	d.w.t.Helper()
	rep.Schema = api.Schema
	if rep.SentAt == 0 {
		rep.SentAt = d.w.now.Unix()
	}
	b, _ := json.Marshal(rep)
	req, _ := http.NewRequest("POST", d.w.url+"/v1/ingest", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+d.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		d.w.t.Fatal(err)
	}
	defer res.Body.Close()
	var r api.Reply
	json.NewDecoder(res.Body).Decode(&r)
	return res.StatusCode, r
}

func key(name string) string { return fmt.Sprintf("%-32s", name)[:32] }

func id(n int) string { return fmt.Sprintf("%032x", n) }

func acct(name string, current bool) api.Account {
	return api.Account{Key: key(name), Email: name[:1] + "***" + name[len(name)-1:] + "@gmail.com", Current: current}
}

func (w *world) call(n int, acct, model string, in, out int64) api.Call {
	a := ""
	if acct != "" {
		a = key(acct)
	}
	return api.Call{ID: id(n), TS: w.now.Unix() - 60, Acct: a, Model: model, Label: model, Input: in, Output: out}
}

func (w *world) gauges(name string, at time.Time, g5, gw, c5, cw float64) (out []api.Reading) {
	for i, b := range []string{"gemini-5h", "gemini-weekly", "3p-5h", "3p-weekly"} {
		win, reset := "5h", w.now.Add(2*time.Hour)
		if i%2 == 1 {
			win, reset = "weekly", w.now.Add(78*time.Hour)
		}
		r := api.Reading{Acct: key(name), Bucket: b, Window: win, Remaining: []float64{g5, gw, c5, cw}[i], ResetAt: reset.Unix() + int64(len(name)*1000), At: at.Unix()}
		if r.Remaining == 1 {
			r.ResetAt = 0
		}
		out = append(out, r)
	}
	return
}

func (w *world) pools(b *browser, query string) (v poolView) {
	w.t.Helper()
	b.ok("GET", "/api/pools"+query, "", &v)
	return
}

func (v poolView) find(t *testing.T, name string) *pool {
	t.Helper()
	for _, p := range v.Pools {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no pool %q", name)
	return nil
}

func (v poolView) total(bucket string) string {
	for _, t := range v.Totals {
		if t.Bucket == bucket {
			return fmt.Sprintf("%.2f/%g", t.Have, t.Units)
		}
	}
	return "none"
}

func near(a, b float64) bool { return abs64(a-b) < 1e-6 }

/* ---------- counting ---------- */

func TestEveryCallCountsOnce(t *testing.T) {
	w := newWorld(t)
	a, b := w.device(0, "pc"), w.device(0, "laptop")
	rep := api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 1000, 10), w.call(2, "main", "gemini-4-neon-high", 2000, 20)}}
	for range 3 {
		if code, _ := a.send(rep); code != 200 {
			t.Fatal(code)
		}
	}
	b.send(rep) // the same conversations copied to a second device
	var u struct {
		Total sum
		Rows  []usageRow
	}
	w.admn.ok("GET", "/api/usage?by=device", "", &u)
	if u.Total.Calls != 2 || u.Total.Input != 3000 || len(u.Rows) != 1 || u.Rows[0].Name != "pc" {
		t.Errorf("%+v", u)
	}
	w.admn.ok("GET", "/api/usage?by=model", "", &u)
	if len(u.Rows) != 1 || u.Rows[0].Key != "gemini-4-neon" || !near(u.Rows[0].USD, (3000*3+30*15)/1e6) {
		t.Errorf("effort levels must be one model with a price: %+v", u.Rows)
	}
	// Someone else's data is a different matter, even with equal ids.
	_, bob := w.sub("bob", "")
	w.device(bob, "vps").send(rep)
	w.admn.ok("GET", "/api/usage?by=group", "", &u)
	if u.Total.Calls != 4 {
		t.Errorf("owners must be independent: %+v", u.Total)
	}
}

func TestIngestRejectsBadData(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	if code, _ := d.send(api.Report{Accounts: []api.Account{{Key: key("x"), Email: "real.name@gmail.com"}}}); code != 400 {
		t.Error("an unmasked address was accepted:", code)
	}
	bad := w.call(1, "", "m", 5, 5)
	neg, future, short := bad, bad, bad
	neg.Input, future.TS, short.ID = -1, w.now.Unix()+1e6, "12"
	d.send(api.Report{Usage: []api.Call{neg, future, short}, Quota: []api.Reading{{Acct: key("ghost"), Bucket: "b", Remaining: .5}}})
	var u struct{ Total sum }
	w.admn.ok("GET", "/api/usage", "", &u)
	if u.Total.Calls != 0 {
		t.Errorf("%+v", u)
	}
	if code, _ := (&dev{w: w, token: "nope"}).send(api.Report{}); code != 401 {
		t.Error("unknown token:", code)
	}
	req, _ := http.NewRequest("POST", w.url+"/v1/ingest", strings.NewReader("not gzip"))
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("Content-Encoding", "gzip")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 400 {
		t.Error(res.Status)
	}
}

func TestDailyUsesLocalDaysAndPriceDates(t *testing.T) {
	w := newWorld(t)
	w.now = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	d := w.device(0, "pc")
	before, after := w.call(1, "", "gemini-3.8-flash", 1e6, 0), w.call(2, "", "gemini-3.8-flash", 1e6, 0)
	before.TS, after.TS = newYear2027-600, newYear2027+600 // 07:50 and 08:10 in Shanghai
	late := w.call(3, "", "gemini-3.8-flash", 1e6, 0)
	late.TS = time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC).Unix() // 23:59 the day before
	d.send(api.Report{Usage: []api.Call{before, after, late}})
	var u struct {
		Total sum
		Daily []timeRow
	}
	w.admn.ok("GET", "/api/usage?days=2", "", &u)
	if !near(u.Total.USD, .75+1.5+.75) {
		t.Errorf("a price change must not touch earlier usage: %v", u.Total.USD)
	}
	n := len(u.Daily)
	if n != 7 || u.Daily[n-1].Day != "2027-01-01" || u.Daily[n-1].Tokens["gemini-3-8-flash"] != 2e6 || u.Daily[n-2].Tokens["gemini-3-8-flash"] != 1e6 {
		t.Errorf("%+v", u.Daily)
	}
	w.admn.ok("GET", "/api/usage?days=1", "", &u)
	if u.Total.Calls != 2 {
		t.Errorf("today: %+v", u.Total)
	}
}

/* ---------- quota ---------- */

// plan sets the plan of the pool with this name.
func (w *world) plan(name, plan string) {
	w.t.Helper()
	p := w.pools(w.admn, "").find(w.t, name)
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", p.ID), `{"plan":"`+plan+`"}`, nil)
}

func TestQuotaIsNotAddedUpWithinAFamily(t *testing.T) {
	w := newWorld(t)
	// The example from the design: a family on Ultra 5x, a spare Pro, a sub-user's Pro.
	pc, mac, ws, nas := w.device(0, "pc"), w.device(0, "mac"), w.device(0, "ws"), w.device(0, "nas")
	old := w.now.Add(-time.Hour)
	pc.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: w.gauges("main", old, .9, .5, .9, .3)})
	mac.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: w.gauges("main", w.now, .62, .41, .88, .19)})
	pc.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: w.gauges("main", old, .9, .5, .9, .3)}) // late delivery
	fam := w.gauges("main", w.now.Add(-time.Minute), .62, .41, .88, .19)
	for i := range fam {
		fam[i].Acct = key("kids")
	}
	ws.send(api.Report{Accounts: []api.Account{acct("kids", true)}, Quota: fam})
	nas.send(api.Report{Accounts: []api.Account{acct("spare", true)}, Quota: w.gauges("spare", w.now, 1, .74, 1, .96)})
	w.plan("m***n@gmail.com", "ultra5")
	w.plan("s***e@gmail.com", "pro")

	v := w.pools(w.admn, "")
	if v.total("gemini-weekly") != "2.79/6" || v.Pending != 1 || v.Counted != 2 {
		t.Errorf("before confirming: %s pending=%d counted=%d", v.total("gemini-weekly"), v.Pending, v.Counted)
	}
	kids, main := v.find(t, "k***s@gmail.com"), v.find(t, "m***n@gmail.com")
	if kids.SameAs != main.ID || main.SameAs != 0 || main.gauge("gemini-weekly").Device != "mac" {
		t.Errorf("shared quota not recognised: %+v %+v", kids, main.gauge("gemini-weekly"))
	}
	if v.find(t, "s***e@gmail.com").SameAs != 0 {
		t.Error("an independent account was called shared")
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", kids.ID), fmt.Sprintf(`{"into":%d}`, main.ID), nil)
	v = w.pools(w.admn, "")
	if v.total("gemini-weekly") != "2.79/6" || v.total("3p-weekly") != "1.91/6" || v.Pending != 0 || len(v.Pools) != 2 || !v.find(t, "m***n@gmail.com").Shared {
		t.Errorf("after merging: %s %+v", v.total("gemini-weekly"), v)
	}
	// A member that shows something else is pointed out.
	ws.send(api.Report{Accounts: []api.Account{acct("kids", true)}, Quota: w.gauges("kids1", w.now, .5, .5, .5, .5)[:0]})
	odd := w.gauges("kids", w.now, .3, .3, .3, .3)
	for i := range odd {
		odd[i].ResetAt += 9000
	}
	ws.send(api.Report{Accounts: []api.Account{acct("kids", true)}, Quota: odd})
	if p := w.pools(w.admn, "").find(t, "m***n@gmail.com"); len(p.Odd) != 1 || p.Odd[0].Name != "k***s@gmail.com" || p.gauge("gemini-weekly").Remaining != .41 {
		t.Errorf("odd %v, %+v", p.Odd, p.gauge("gemini-weekly"))
	}
}

// An account is known before its quota is, and for good if nothing may ask for it.
func TestAccountWithoutReadings(t *testing.T) {
	w := newWorld(t)
	w.device(0, "pc").send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 5, 0)}})
	w.plan("m***n@gmail.com", "pro")
	if _, text := w.admn.do("GET", "/api/pools", ""); !strings.Contains(text, `"gauges":[]`) || !strings.Contains(text, `"totals":[]`) {
		t.Error("the panel expects lists:", text)
	}
}

func TestIndependentVerdictSticks(t *testing.T) {
	w := newWorld(t)
	a, b := w.device(0, "a"), w.device(0, "b")
	g := w.gauges("one", w.now, .5, .5, .5, .5)
	a.send(api.Report{Accounts: []api.Account{acct("one", true)}, Quota: g})
	for i := range g {
		g[i].Acct = key("two")
	}
	b.send(api.Report{Accounts: []api.Account{acct("two", true)}, Quota: g})
	w.plan("o***e@gmail.com", "pro")
	w.plan("t***o@gmail.com", "pro")
	v := w.pools(w.admn, "")
	if v.total("gemini-5h") != "0.50/1" {
		t.Error(v.total("gemini-5h"))
	}
	two := v.find(t, "t***o@gmail.com")
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", two.ID), fmt.Sprintf(`{"apart":%d}`, two.SameAs), nil)
	if v = w.pools(w.admn, ""); v.total("gemini-5h") != "1.00/2" || v.Pending != 0 {
		t.Error(v.total("gemini-5h"), v.Pending)
	}
}

func TestResetAndClockSkew(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: w.gauges("main", w.now, .2, .4, 1, 1)})
	w.plan("m***n@gmail.com", "pro")
	w.now = w.now.Add(4 * time.Hour)
	g := w.pools(w.admn, "").Pools[0].gauge("gemini-5h")
	if !g.Assumed || g.Remaining != 1 {
		t.Errorf("a window that is over counts as full, but marked: %+v", g)
	}
	if g = w.pools(w.admn, "").Pools[0].gauge("gemini-weekly"); g.Assumed || g.Remaining != .4 {
		t.Errorf("%+v", g)
	}
	// This device's clock runs a day ahead; its reading must not beat later ones.
	fast := w.device(0, "fast")
	ahead := w.now.Add(24 * time.Hour)
	_, r := fast.send(api.Report{SentAt: ahead.Unix(), Accounts: []api.Account{acct("main", true)}, Quota: []api.Reading{{Acct: key("main"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .35, ResetAt: w.now.Add(50 * time.Hour).Unix(), At: ahead.Unix()}}})
	if r.QuotaAt[key("main")] != ahead.Unix() {
		t.Error("ages must be given in the device's own time")
	}
	w.now = w.now.Add(time.Minute)
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: []api.Reading{{Acct: key("main"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .3, ResetAt: w.now.Add(50 * time.Hour).Unix(), At: w.now.Unix()}}})
	if g := w.pools(w.admn, "").Pools[0].gauge("gemini-weekly"); g.Remaining != .3 {
		t.Errorf("%+v", g)
	}
}

func TestShareOfEachFamilyMember(t *testing.T) {
	w := newWorld(t)
	b, err := os.ReadFile("../agycli/testdata/usage_family.json")
	if err != nil {
		t.Fatal(err)
	}
	real, err := agycli.ParseUsage(b, w.now)
	if err != nil {
		t.Fatal(err)
	}
	a, c := w.device(0, "a"), w.device(0, "c")
	for i, d := range []*dev{a, c} {
		name := []string{"dad", "mum"}[i]
		q := append([]api.Reading(nil), real...)
		for j := range q {
			q[j].Acct = key(name)
		}
		u := w.call(10+i, name, "gemini-4-neon", int64(i+1)*1e6, 0)   // $3 and $6
		o := w.call(20+i, name, "claude-opus-5-5", 0, int64(i+1)*1e5) // $2 and $4
		old := w.call(30+i, name, "gemini-4-neon", 5e6, 0)
		old.TS = w.now.Add(-6 * 24 * time.Hour).Unix() // before this week's window
		d.send(api.Report{Accounts: []api.Account{acct(name, true)}, Usage: []api.Call{u, o, old}, Quota: q})
	}
	v := w.pools(w.admn, "")
	mum, dad := v.find(t, "m***m@gmail.com"), v.find(t, "d***d@gmail.com")
	if mum.SameAs != dad.ID {
		t.Fatal("two members with the real family readings were not recognised")
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", mum.ID), fmt.Sprintf(`{"into":%d}`, dad.ID), nil)
	w.plan("d***d@gmail.com", "pro")

	if g := w.pools(w.admn, "").Pools[0].gauge("gemini-weekly"); g.CapacityUSD != 120 || !near(g.Members[0].Share, .05) {
		t.Errorf("the default baseline: %+v", g)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{}}`, nil)
	p := w.pools(w.admn, "").Pools[0]
	g := p.gauge("gemini-weekly")
	if g.CapacityUSD != 0 || len(g.Members) != 2 || g.Members[0].Name != "m***m@gmail.com" || !near(g.Members[0].USD, 6) || !near(g.Members[1].USD, 3) || g.Members[0].Share != 0 {
		t.Errorf("without a baseline there are dollars but no shares: %+v", g)
	}
	// 41.0% of the week is gone and $9 were counted, so a Pro week is worth about $21.94.
	var st settings
	w.admn.ok("GET", "/api/admin/settings", "", &st)
	if e := st.Estimate["gemini-weekly"]; !near(e.USD, 9/(1-0.5897426009178162)) || e.Pool != "d***d@gmail.com" {
		t.Errorf("estimate %+v", e)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":30,"3p-weekly":200,"gemini-5h":0}}`, nil)
	v = w.pools(w.admn, "")
	g = v.Pools[0].gauge("gemini-weekly")
	if !near(g.CapacityUSD, 30) || !near(g.Members[0].Share, .2) || !near(g.Members[1].Share, .1) || !near(g.OtherUSD, 30*(1-0.5897426009178162)-9) {
		t.Errorf("%+v", g)
	}
	if c := v.Pools[0].gauge("3p-weekly"); !near(c.Members[0].USD, 4) || !near(c.Members[0].Share, .02) {
		t.Errorf("%+v", c)
	}
	if tot := v.Totals[1]; tot.Bucket != "gemini-weekly" || !near(tot.USD, 30) || !near(tot.HaveUSD, 30*0.5897426009178162) {
		t.Errorf("%+v", tot)
	}
	// On Ultra 20x the same dollars are a twentieth of the share.
	w.plan("d***d@gmail.com", "ultra20")
	if g = w.pools(w.admn, "").Pools[0].gauge("gemini-weekly"); !near(g.Members[0].Share, .01) {
		t.Errorf("%+v", g.Members)
	}
}

// While nobody has said whether some pools share a quota, the usage of each of them is recorded
// for all. What is missing is the same before and after they are merged.
func TestUnrecordedUsageOfAFamily(t *testing.T) {
	w := newWorld(t)
	bob, id := w.sub("bob", "")
	names, reset := []string{"one", "two", "tri"}, w.now.Add(50*time.Hour)
	for i, name := range names {
		d := w.device(map[bool]int64{true: id}[name == "tri"], name) // $3, $6 and $9
		d.send(api.Report{Accounts: []api.Account{acct(name, true)}, Usage: []api.Call{w.call(i+1, name, "gemini-4-neon", int64(i+1)*1e6, 0)}, Quota: []api.Reading{
			{Acct: key(name), Bucket: "gemini-weekly", Window: "weekly", Remaining: .75, ResetAt: reset.Unix(), At: w.now.Unix()}}})
	}
	var ids []int64
	for _, p := range w.pools(w.admn, "").Pools {
		ids = append(ids, p.ID)
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", p.ID), `{"plan":"pro"}`, nil) // $30 of $120 are gone
	}
	missing := func(b *browser, query string) string {
		t.Helper()
		out := []string{}
		for _, p := range w.pools(b, query).Pools {
			out = append(out, fmt.Sprintf("%.4g", p.gauge("gemini-weekly").OtherUSD))
		}
		return strings.Join(out, " ")
	}
	if got := missing(w.admn, ""); got != "12 12 12" {
		t.Error("not confirmed:", got)
	}
	for query, want := range map[string]string{"?user=1": "12 12", fmt.Sprintf("?user=%d", id): "12"} { // the header picks pools
		if got := missing(w.admn, query); got != want {
			t.Errorf("not confirmed, %s: %s", query, got)
		}
	}
	if got := missing(bob, ""); got != "21" { // he only sees his own
		t.Error("for a sub-user:", got)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", ids[1]), fmt.Sprintf(`{"into":%d}`, ids[0]), nil)
	if got := missing(w.admn, ""); got != "12 12" {
		t.Error("two of them merged:", got)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", ids[2]), fmt.Sprintf(`{"apart":%d}`, ids[0]), nil)
	if got := missing(w.admn, ""); got != "21 21" {
		t.Error("the third one has a quota of its own:", got)
	}
}

// The quota for some models may grow less with the plan than that for others.
func TestPlansByBucket(t *testing.T) {
	w := newWorld(t)
	names := []string{"main", "spare", "gratis"}
	rep := api.Report{Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 1e6, 0), w.call(2, "main", "claude-opus-5-5", 1e6, 0)}} // $3 and $4
	for i, name := range names {
		rep.Accounts = append(rep.Accounts, acct(name, i == 0))
		rep.Quota = append(rep.Quota, w.gauges(name, w.now, .5, []float64{.4, .7, .1}[i], .5, []float64{.2, .9, .5}[i])...)
	}
	w.device(0, "pc").send(rep)
	pools := []string{"m***n@gmail.com", "s***e@gmail.com", "g***s@gmail.com"}
	for i, plan := range []string{"ultra5", "pro", "free"} {
		w.plan(pools[i], plan)
	}
	main := w.pools(w.admn, "").find(t, pools[0]).ID
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", main), `{"limits":{"1":{"gemini-weekly":1,"3p-weekly":3}}}`, nil)
	w.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":100,"3p-weekly":50}}`, nil)

	// want compares the totals of both weeks, the pools they cover, what the first pool is worth, the
	// limits that are exceeded and what the settings show.
	want := func(when, expected string) {
		t.Helper()
		v, over := w.pools(w.admn, ""), []*limited{}
		w.admn.ok("GET", "/api/alerts", "", &over)
		var st settings
		w.admn.ok("GET", "/api/admin/settings", "", &st)
		units, _ := json.Marshal(st.Units)
		p := v.find(t, pools[0])
		got := fmt.Sprintf("%s %s %s, %d+%d, $%g $%g, %s, $%.4g %s", v.total("gemini-weekly"), v.total("3p-5h"), v.total("3p-weekly"), v.Counted, v.Free,
			p.gauge("gemini-weekly").CapacityUSD, p.gauge("3p-weekly").CapacityUSD, told(over), st.Estimate["3p-weekly"].USD, strings.NewReplacer(`"`, "", "gemini-", "g", "3p-", "c", "weekly", "w").Replace(string(units)))
		if got != expected {
			t.Errorf("%s:\n got %s\nwant %s", when, got, expected)
		}
	}
	set := func(units string) { w.admn.ok("PUT", "/api/admin/settings", `{"plan_units":`+units+`}`, nil) }
	const usual = "{free:{},ultra20:{c5h:20,cw:20,g5h:20,gw:20},ultra5:{c5h:5,cw:5,g5h:5,gw:5}}"
	want("as Google says", "2.70/6 3.00/6 1.90/6, 2+1, $500 $250, , $1 "+usual)
	set(`{"ultra5":{"3p-weekly":2.5}}`)
	want("less for some", "2.70/6 3.00/6 1.40/3.5, 2+1, $500 $125, m***n@gmail.com/boss/3p 3.2/3!, $2 "+strings.Replace(usual, "ultra5:{c5h:5,cw:5", "ultra5:{c5h:5,cw:2.5", 1))
	set(`{"ultra5":{"3p-5h":0},"free":{"gemini-weekly":0.5}}`)
	want("nothing for one, and a free plan", "2.75/6.5 0.50/1 1.40/3.5, 3+0, $500 $125, m***n@gmail.com/boss/3p 3.2/3!, $2 {free:{gw:0.5},ultra20:{c5h:20,cw:20,g5h:20,gw:20},ultra5:{c5h:0,cw:2.5,g5h:5,gw:5}}")
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", main), `{"plan":"custom","units":2}`, nil)
	want("a pool with a number of its own", "1.55/3.5 1.50/3 1.30/3, 3+0, $200 $100, m***n@gmail.com/boss/3p 4/3! m***n@gmail.com/boss/gemini 1.5/1!, $2.5 {free:{gw:0.5},ultra20:{c5h:20,cw:20,g5h:20,gw:20},ultra5:{c5h:0,cw:2.5,g5h:5,gw:5}}")
	w.plan(pools[0], "ultra5")
	for _, units := range []string{`{"pro":{"3p-weekly":2}}`, `{"custom":{"3p-weekly":2}}`, `{"":{"3p-weekly":2}}`, `{"ultra5":{"3p-weekly":-1}}`, `{"ultra5":{"3p-weekly":10001}}`, `{"ultra5":{"3p-weekly":"x"}}`, `{"ultra5":{"":2}}`} {
		if code, _ := w.admn.do("PUT", "/api/admin/settings", `{"plan_units":`+units+`}`); code != 400 {
			t.Errorf("%s: %d", units, code)
		}
	}
	set(`{"ultra5":{"3p-weekly":null,"3p-5h":5},"free":{"gemini-weekly":0}}`)
	want("as before", "2.70/6 3.00/6 1.90/6, 2+1, $500 $250, , $1 "+usual)
	var kept string
	if w.s.db.QueryRow(`SELECT value FROM settings WHERE key='plan_units'`).Scan(&kept); kept != `{"free":{},"ultra5":{}}` {
		t.Error("what is as usual was kept:", kept)
	}
}

/* ---------- prices ---------- */

// What an account used of a quota is counted in the window that quota is in right now, for
// each window and each group of models separately.
func TestUsageIsCountedInTheRunningWindow(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	start := w.now
	reading := func(bucket, window string, left float64, reset time.Time) api.Reading {
		return api.Reading{Acct: key("main"), Bucket: bucket, Window: window, Remaining: left, ResetAt: reset.Unix(), At: w.now.Unix()}
	}
	n := 0
	// Prices per million input tokens: Neon $3, Opus $4.
	use := func(model string, millions int64, at time.Time) api.Call {
		n++
		c := w.call(n, "main", model, millions*1e6, 0)
		c.TS = at.Unix()
		return c
	}
	want := func(when, bucket string, usd float64) {
		t.Helper()
		g := w.pools(w.admn, "").Pools[0].gauge(bucket)
		got := -1.0 // nothing is shown
		if len(g.Members) == 1 {
			got = g.Members[0].USD
			if length := g.ResetAt - g.From; g.ResetAt != 0 && length != int64(windowLength(g.Window)/time.Second) {
				t.Errorf("%s, %s: the window is %d s long", when, bucket, length)
			}
		}
		if !near(got, usd) {
			t.Errorf("%s, %s: $%g, want $%g", when, bucket, got, usd)
		}
	}

	// The five hours began three hours ago, the week four days ago.
	fiveHours, week := start.Add(2*time.Hour), start.Add(3*24*time.Hour)
	d.send(api.Report{Accounts: []api.Account{acct("main", true)},
		Quota: []api.Reading{reading("gemini-5h", "5h", .5, fiveHours), reading("gemini-weekly", "weekly", .5, week), reading("3p-5h", "5h", .5, start.Add(4*time.Hour)), reading("3p-weekly", "weekly", .5, week)},
		Usage: []api.Call{
			use("gemini-4-neon", 1, start.Add(-time.Hour)),                     // $3 in both windows
			use("gemini-4-neon", 2, start.Add(-3*time.Hour-10*time.Minute)),    // $6 before the five hours
			use("gemini-4-neon", 4, start.Add(-4*24*time.Hour-10*time.Minute)), // $12 before the week
			use("claude-opus-5-5", 1, start.Add(-30*time.Minute)),              // $4 in both windows of the other group
			use("claude-opus-5-5", 2, start.Add(-90*time.Minute)),              // $8 before its five hours, which began later
		}})
	want("running", "gemini-5h", 3)
	want("running", "gemini-weekly", 9)
	want("running", "3p-5h", 4)
	want("running", "3p-weekly", 12)

	// The five hours are over. Agy has not told yet when the next ones began, but whatever was used
	// since then belongs to them.
	w.now = start.Add(3 * time.Hour)
	d.send(api.Report{Usage: []api.Call{use("gemini-4-neon", 8, w.now)}, Accounts: []api.Account{acct("main", true)}}) // $24
	want("over", "gemini-5h", 24)
	want("over", "gemini-weekly", 33)

	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: []api.Reading{reading("gemini-5h", "5h", .9, w.now.Add(5*time.Hour))}})
	want("next window", "gemini-5h", 24)
	want("next window", "gemini-weekly", 33)

	// Five hours after that, there may have been several windows since.
	w.now = start.Add(8*time.Hour + 5*time.Minute)
	d.send(api.Report{Usage: []api.Call{use("gemini-4-neon", 1, w.now)}, Accounts: []api.Account{acct("main", true)}}) // $3
	want("over again", "gemini-5h", 3)
	w.now = start.Add(13 * time.Hour)
	want("long ago", "gemini-5h", -1)
	want("long ago", "gemini-weekly", 36)

	// A window that had not begun begins with what is used next.
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: []api.Reading{reading("gemini-5h", "5h", 1, time.Unix(0, 0))}})
	want("not begun", "gemini-5h", 0)
	w.now = w.now.Add(4 * time.Hour)
	d.send(api.Report{Usage: []api.Call{use("gemini-4-neon", 2, w.now.Add(-3*time.Hour))}, Accounts: []api.Account{acct("main", true)}}) // $6
	want("begun since", "gemini-5h", 6)
	w.now = w.now.Add(time.Hour)
	want("perhaps over", "gemini-5h", -1)
	d.send(api.Report{Usage: []api.Call{use("gemini-4-neon", 2, w.now)}, Accounts: []api.Account{acct("main", true)}, Quota: []api.Reading{reading("gemini-5h", "5h", .7, time.Unix(0, 0))}})
	want("nobody says until when", "gemini-5h", -1)
}

// The ids are those a real device reported.
func TestOneModelWithSeveralIds(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	n := 0
	send := func(id, label string, millions int64) {
		n++
		c := w.call(n, "main", id, millions*1e6, 0)
		c.Label = label
		d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{c}})
	}
	send("gemini-neon", "Gemini Neon (High)", 1) // before anything else of that name is known
	send("gemini-4-neon", "Gemini 4 Neon (High)", 4)
	send("gemini-4-neon-c", "Gemini 4 Neon (Medium)", 2)
	send("gemini-4-hydrogen-tiered", "Gemini Hydrogen", 1)
	send("gemini-3-8-flash-tiered", "", 1)
	send("gemini-4-helium", "Gemini Helium (High)", 1)
	send("gemini-3-8-flash-lite", "", 1)                      // another model, without a price
	send("claude-opus-5-5-fast", "Claude Opus 5.5 (Fast)", 1) // costs more than Opus, so its price is not known

	type row struct {
		Key, Name string
		Calls     int64
		Input     int64
		USD       float64
		Unpriced  int64
		Parts     []row
	}
	usage := func() (out map[string]row, daily map[string]int64) {
		var u struct {
			Rows  []row
			Daily []timeRow
		}
		w.admn.ok("GET", "/api/usage", "", &u)
		out, daily = map[string]row{}, map[string]int64{}
		for _, r := range u.Rows {
			if out[r.Name].Key != "" {
				t.Errorf("%q is listed twice", r.Name)
			}
			out[r.Name] = r
		}
		for _, d := range u.Daily {
			for m, x := range d.Tokens {
				daily[m] += x
			}
		}
		return
	}
	rows, daily := usage()
	neon := rows["Gemini 4 Neon"]
	if neon.Key != "gemini-4-neon" || neon.Calls != 3 || neon.Input != 7e6 || !near(neon.USD, 21) || neon.Unpriced != 0 || daily["gemini-4-neon"] != 7e6 {
		t.Errorf("%+v %v", neon, daily)
	}
	var parts []string
	for _, p := range neon.Parts {
		parts = append(parts, fmt.Sprintf("%s=%s/%d/$%g", p.Key, p.Name, p.Input/1e6, p.USD))
	}
	if got := strings.Join(parts, " "); got != "gemini-4-neon=/4/$12 gemini-4-neon-c=Gemini 4 Neon/2/$6 gemini-neon=/1/$3" {
		t.Error("details:", got)
	}
	for name, key := range map[string]string{"Gemini 4 Hydrogen": "gemini-4-hydrogen", "Gemini 3.8 Flash": "gemini-3-8-flash"} {
		if r := rows[name]; r.Key != key || r.USD == 0 || len(r.Parts) != 1 {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := rows["Gemini Helium"]; r.Key != "gemini-4-helium" || r.USD == 0 || r.Parts != nil {
		t.Errorf("an id of its own needs no details: %+v", r)
	}
	for _, name := range []string{"Gemini 3.8 Flash Lite", "Claude Opus 5.5 (Fast)"} {
		if r := rows[name]; r.Calls != 1 || r.Unpriced == 0 {
			t.Errorf("%s was taken for something else: %+v", name, r)
		}
	}
	var raw string
	w.s.db.QueryRow(`SELECT group_concat(DISTINCT model) FROM usage WHERE model LIKE '%neon%'`).Scan(&raw)
	if strings.Count(raw, ",") != 2 {
		t.Error("the recorded ids are gone:", raw)
	}

	// The next generation does not take over what was used of this one.
	if err := w.s.applyFeed(context.Background(), "x", map[string]tiered{"gemini-5-neon": {0: {9, 1, 9, 90}}}); err != nil {
		t.Fatal(err)
	}
	send("gemini-5-neon", "Gemini 5 Neon", 1)
	send("gemini-neon", "Gemini Neon (High)", 1)
	rows, _ = usage()
	if rows["Gemini 5 Neon"].Calls != 1 || !near(rows["Gemini 5 Neon"].USD, 9) || rows["Gemini 4 Neon"].Calls != 4 {
		t.Errorf("%+v", rows)
	}

	var ps []priceView
	w.admn.ok("GET", "/api/admin/prices", "", &ps)
	ids := map[string]string{}
	for _, p := range ps {
		for _, x := range p.IDs {
			ids[p.Model] += fmt.Sprintf("%s=%s/%d/%d/%v ", x.Key, x.Name, x.Tokens/1e6, x.Calls, x.Last > w.now.Unix()-3600)
		}
		if p.Model == "gemini-4-neon" && (!p.Used || p.Now.Input != 3) || p.Model == "gemini-4-neon-c" {
			t.Errorf("%+v", p)
		}
	}
	if want := map[string]string{
		"gemini-4-neon":     "gemini-4-neon=/4/1/true gemini-4-neon-c=Gemini 4 Neon/2/1/true gemini-neon=/2/2/true ",
		"gemini-4-hydrogen": "gemini-4-hydrogen-tiered=Gemini Hydrogen/1/1/true ",
		"gemini-3-8-flash":  "gemini-3-8-flash-tiered=/1/1/true ",
	}; !maps.Equal(ids, want) {
		t.Errorf("ids in the price list: %q", ids)
	}
}

func TestQuotaFactor(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	q := []api.Reading{{Acct: key("main"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: w.now.Add(50 * time.Hour).Unix(), At: w.now.Unix()}}
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Quota: q, Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 1e6, 0), w.call(2, "main", "gemini-4-carbon", 1e6, 0)}}) // $3 and $4
	w.plan("m***n@gmail.com", "pro")
	gauge := func() *gauge { return w.pools(w.admn, "").Pools[0].gauge("gemini-weekly") }
	if g := gauge(); !near(g.Members[0].USD, 7) || !near(g.Members[0].Share, 7./120) {
		t.Errorf("%+v", g)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"gemini-4-carbon":2.5}}`, nil)
	w.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"gemini-4-neon":0.5}}`, nil) // one at a time
	if g := gauge(); !near(g.Members[0].USD, 11.5) || !near(g.Members[0].Share, 11.5/120) || !near(g.OtherUSD, 60-11.5) {
		t.Errorf("%+v", g)
	}
	var st settings
	w.admn.ok("GET", "/api/admin/settings", "", &st)
	if e := st.Estimate["gemini-weekly"]; !near(e.USD, 23) || st.Base["gemini-weekly"] != 120 {
		t.Errorf("%+v %v", e, st.Base)
	}
	var u struct{ Total sum }
	if w.admn.ok("GET", "/api/usage", "", &u); !near(u.Total.USD, 7) || !near(u.Total.Weighted, 11.5) {
		t.Errorf("the cost at API prices must not change, the other is that of the quota: %g %g", u.Total.USD, u.Total.Weighted)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"gemini-4-carbon":1,"gemini-4-neon":1}}`, nil)
	if g := gauge(); !near(g.Members[0].USD, 7) {
		t.Errorf("%+v", g)
	}
	if code, _ := w.admn.do("PUT", "/api/admin/settings", `{"quota_factor":{"x":-1}}`); code != 400 {
		t.Error("a negative factor was accepted")
	}
}

func TestCanonicalNames(t *testing.T) {
	for _, c := range [][4]string{
		{"gemini-4-neon", "Gemini 4 Neon (High)", "gemini-4-neon", "Gemini 4 Neon"},
		{"gemini-4-neon-xhigh", "", "gemini-4-neon", "gemini-4-neon"},
		{"claude-opus-5-5", "Claude Opus 5.5 (Thinking)", "claude-opus-5-5", "Claude Opus 5.5"},
		{"claude-opus-5.5@20260901", "Claude Opus 5.5", "claude-opus-5-5", "Claude Opus 5.5"},
		{"claude-haiku-4-5-20251001", "", "claude-haiku-4-5", "claude-haiku-4-5"},
		{"gemini-pro-default", "Gemini 3.1 Pro (High)", "gemini-3-1-pro", "Gemini 3.1 Pro"},
		{"MODEL_PLACEHOLDER_M16", "Gemini 9 Boron (Low)", "gemini-9-boron", "Gemini 9 Boron"},
		{"chat_20706", "Claude Opus 5.5 (Thinking)", "claude-opus-5-5", "Claude Opus 5.5"},
		{"grok-5", "Grok 5 (High)", "grok-5", "Grok 5"}, // nobody we know, but the id is as good as the name
		{"unknown", "", "unknown", "unknown"},
		{"gemini-3.1-pro-preview", "", "gemini-3-1-pro", "gemini-3-1-pro"},
		{"gemini-pro-orchestrator-neon", "Orchestrator (Neon)", "gemini-pro-orchestrator-neon", "Orchestrator (Neon)"},
		{"", "", "unknown", "unknown"},
	} {
		if k, n := canonical(c[0], c[1]); k != c[2] || n != c[3] {
			t.Errorf("canonical(%q, %q) = %q, %q", c[0], c[1], k, n)
		}
	}
}

func TestPriceLayers(t *testing.T) {
	w := newWorld(t)
	ctx, now := context.Background(), w.now.Unix()
	at := func(m string, t int64, tier int) string {
		p, ok := w.s.prices.at(m, t, tier)
		return fmt.Sprint(ok, p.Source, p.Input)
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	check("agy's spelling", at("gemini-4-helium", now, 0), "truebuiltin1.5")
	check("announced increase, before", at("gemini-3-8-flash", newYear2027-1, 0), "truebuiltin0.75")
	check("announced increase, after", at("gemini-3-8-flash", newYear2027, 0), "truebuiltin1.5")
	check("long prompt", at("gemini-3-1-pro", now, tierOf(200_001)), "truebuiltin4")
	check("short prompt", at("gemini-3-1-pro", now, tierOf(200_000)), "truebuiltin2")
	check("unknown", at("gemini-5-boron", now, 0), "false0")

	list := func(neon, flash, boron float64) map[string]tiered {
		return map[string]tiered{"gemini-4-neon": {0: {neon, .15, neon, 15}}, "gemini-3-8-flash": {0: {flash, .1, flash, 7}}, "gemini-5-boron": {0: {boron, 1, boron, 50}}, "unused": {0: {1, 1, 1, 1}}}
	}
	if err := w.s.applyFeed(ctx, "x", list(3, 1.5, 10)); err != nil { // says 1.5 although 0.75 still applies
		t.Fatal(err)
	}
	check("the first look at a list must not override a known price", at("gemini-3-8-flash", now, 0), "truebuiltin0.75")

	// A model released after this program: its price is already in the stored list.
	d := w.device(0, "pc")
	d.send(api.Report{Usage: []api.Call{w.call(1, "", "gemini-5-boron-high", 1e6, 0)}})
	check("new model", at("gemini-5-boron", now-1e6, 0), "trueauto10")
	d.send(api.Report{Usage: []api.Call{w.call(2, "", "gemini-6-carbyne", 1e6, 0)}})
	select {
	case <-w.s.wakeCh:
	default:
		t.Error("a model without any price must trigger an update")
	}
	var u struct {
		Total    sum
		Unpriced []string
	}
	w.admn.ok("GET", "/api/usage", "", &u)
	if !near(u.Total.USD, 10) || u.Total.Unpriced != 1e6 || len(u.Unpriced) != 1 {
		t.Errorf("unpriced usage must be visible: %+v", u)
	}

	w.now = w.now.Add(time.Hour)
	later := w.now.Unix()
	if err := w.s.applyFeed(ctx, "x", list(2, 1.5, 10)); err != nil {
		t.Fatal(err)
	}
	check("a change in the list applies from now on", at("gemini-4-neon", later, 0), "trueauto2")
	check("and leaves history alone", at("gemini-4-neon", later-1, 0), "truebuiltin3")
	if err := w.s.applyFeed(ctx, "other", list(3, .75, 11)); err != nil {
		t.Fatal(err)
	}
	check("another list is no change", at("gemini-4-neon", later, 0), "trueauto2")

	w.admn.ok("PUT", "/api/admin/prices", `{"model":"gemini-4-neon","input":7,"cache_read":1,"cache_write":7,"output":9}`, nil)
	check("custom wins", at("gemini-4-neon", later, 0), "truecustom7")
	check("for all history", at("gemini-4-neon", 0, 3), "truecustom7")
	w.admn.ok("PUT", "/api/admin/prices", `{"model":"gemini-4-neon","remove":true}`, nil)
	check("custom removed", at("gemini-4-neon", later, 0), "trueauto2")
	if code, _ := w.admn.do("PUT", "/api/admin/prices", `{"model":"x","input":-1}`); code != 400 {
		t.Error("negative price accepted")
	}
}

func TestParseFeeds(t *testing.T) {
	a, err := parseFeed([]byte(`{"google":{"models":{"gemini-9.1-pro-preview":{"cost":{"input":2,"output":12,"cache_read":0.2,"tiers":[{"input":4,"output":18,"cache_read":0.4,"tier":{"type":"context","size":200000}}]}},"free":{}}},"acme":{"models":{"zzz":{"cost":{"input":1,"output":1}}}}}`))
	if err != nil || len(a) != 1 || a["gemini-9-1-pro"][0] != (rate{2, .2, 2, 12}) || a["gemini-9-1-pro"][200000] != (rate{4, .4, 4, 18}) {
		t.Errorf("models.dev: %v %v", a, err)
	}
	b, err := parseFeed([]byte(`{"sample_spec":{"x":1},"gemini/gemini-4-neon":{"litellm_provider":"gemini","input_cost_per_token":3e-06,"output_cost_per_token":1.5e-05,"cache_read_input_token_cost":1.5e-07},
		"claude-opus-5-5":{"litellm_provider":"anthropic","input_cost_per_token":4e-06,"output_cost_per_token":2e-05,"cache_read_input_token_cost":2e-07,"cache_creation_input_token_cost":5e-06},"bedrock/claude-opus-5-5":{"litellm_provider":"bedrock","input_cost_per_token":9}}`))
	if err != nil || b["gemini-4-neon"][0] != (rate{3, .15, 3, 15}) || b["claude-opus-5-5"][0] != (rate{4, .2, 5, 20}) {
		t.Errorf("litellm: %v %v", b, err)
	}
	for _, x := range []string{``, `[]`, `{}`, `<html>`} {
		if _, err := parseFeed([]byte(x)); err == nil {
			t.Errorf("accepted %q", x)
		}
	}
	// Real downloads, when available: every built-in price must agree with at least one.
	if dir := os.Getenv("FEED_DIR"); dir != "" {
		var lists []map[string]tiered
		for _, f := range []string{"modelsdev.json", "litellm.json"} {
			x, err := os.ReadFile(dir + "/" + f)
			if err != nil {
				t.Fatal(err)
			}
			m, err := parseFeed(x)
			if err != nil {
				t.Fatal(f, err)
			}
			t.Log(f, len(m), "models")
			lists = append(lists, m)
		}
		for _, p := range builtin {
			if strings.Contains(p.Model, "orchestrator") {
				continue
			}
			ok := false
			for _, l := range lists {
				got := l[p.Model][p.Over]
				ok = ok || got == p.rate
			}
			if !ok {
				t.Errorf("%s over %d: built in %+v, lists %+v / %+v", p.Model, p.Over, p.rate, lists[0][p.Model], lists[1][p.Model])
			}
		}
	}
}

/* ---------- people ---------- */

func TestOnlyAdministratorsChangeThings(t *testing.T) {
	w := newWorld(t)
	bob, bobID := w.sub("bob", "")
	_, amyID := w.sub("amy", "")
	// The only exceptions are one's own webhooks and devices.
	for _, p := range [][2]string{{"GET", "users"}, {"POST", "users"}, {"PUT", "users/1"}, {"DELETE", "users/1"}, {"POST", "users/1/link"}, {"POST", "users/1/deploy"}, {"DELETE", "users/1/deploy"},
		{"POST", "groups"}, {"PUT", "groups/1"}, {"DELETE", "groups/1"}, {"PUT", "devices/1"}, {"DELETE", "devices/1"}, {"PUT", "accounts/1"}, {"PUT", "pools/1"},
		{"GET", "resets"}, {"PUT", "resets"}, {"GET", "settings"}, {"PUT", "settings"}, {"GET", "prices"}, {"PUT", "prices"}, {"POST", "prices/refresh"}} {
		if code, _ := bob.do(p[0], "/api/admin/"+p[1], "{}"); code != 403 {
			t.Errorf("%s %s as sub-user: %d", p[0], p[1], code)
		}
		if code, _ := w.browser().do(p[0], "/api/admin/"+p[1], "{}"); code != 401 {
			t.Errorf("%s %s signed out: %d", p[0], p[1], code)
		}
	}
	if code, _ := bob.do("GET", fmt.Sprintf("/api/usage?as=%d", amyID), ""); code != 403 {
		t.Error("only administrators may preview")
	}
	if code, _ := bob.do("PUT", fmt.Sprintf("/api/admin/users/%d", bobID), "{"+see("all=uqad")+"}"); code != 403 {
		t.Error("a sub-user changed its own permissions")
	}
}

// T3 Code signs in separately, so that a device can have two accounts in use.
func TestTwoAccountsSignedInOnOneDevice(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	account := func() string {
		var ds []struct{ Account string }
		w.admn.ok("GET", "/api/devices", "", &ds)
		return ds[0].Account
	}
	d.send(api.Report{Accounts: []api.Account{acct("main", true), acct("side", true), acct("former", false)}})
	if a := account(); a != "m***n@gmail.com、s***e@gmail.com" {
		t.Error(a)
	}
	d.send(api.Report{Accounts: []api.Account{acct("main", false), acct("side", true)}})
	if a := account(); a != "s***e@gmail.com" {
		t.Error(a)
	}
}

func TestDeviceGroupOverride(t *testing.T) {
	w := newWorld(t)
	w.admn.ok("POST", "/api/admin/groups", `{"name":"g2"}`, nil)
	eve, _ := w.sub("eve", `,"group":2,`+see("group=uqd"))
	w.device(0, "shown").send(api.Report{})
	var ds []deviceView
	eve.ok("GET", "/api/devices", "", &ds)
	if len(ds) != 0 {
		t.Fatal(ds)
	}
	w.admn.ok("GET", "/api/devices", "", &ds)
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), `{"group":2}`, nil)
	eve.ok("GET", "/api/devices", "", &ds)
	if len(ds) != 1 || ds[0].Name != "shown" || ds[0].Owner != "" {
		t.Errorf("%+v", ds)
	}
}

func TestDeployCodesAndRevocation(t *testing.T) {
	w := newWorld(t)
	bob, bobID := w.sub("bob", `,"device_limit":2`)
	var c struct{ Code, Unix, Windows string }
	w.admn.ok("POST", fmt.Sprintf("/api/admin/users/%d/deploy", bobID), "", &c)
	if !strings.HasPrefix(c.Unix, "curl -fsSL "+w.url+"/install.sh | sh -s -- --token ") || !strings.Contains(c.Windows, c.Code) {
		t.Errorf("%+v", c)
	}
	d, code, _ := w.enroll(strings.ToLower(strings.ReplaceAll(c.Code, "-", " ")), "ubuntu") // typed by hand
	d2, code2, _ := w.enroll(c.Code, "ubuntu")
	if code != 200 || code2 != 200 || d.name != "ubuntu" || d2.name != "ubuntu-2" {
		t.Error(code, code2, d.name, d2.name)
	}
	if _, code, text := w.enroll(c.Code, "third"); code != 403 || !strings.Contains(text, "上限") {
		t.Error("device limit:", code, text)
	}
	if _, code, _ := w.enroll("AAAA-BBBB-CCCC-DDDD", "x"); code != 400 {
		t.Error("made-up code:", code)
	}
	w.now = w.now.Add(8 * 24 * time.Hour)
	if _, code, _ := w.enroll(c.Code, "late"); code != 400 {
		t.Error("expired code:", code)
	}
	if code, _ := d.send(api.Report{Usage: []api.Call{w.call(1, "", "m", 5, 0)}}); code != 200 {
		t.Error(code)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", bobID), `{"active":false}`, nil)
	if code, _ := d.send(api.Report{}); code != 401 {
		t.Error("a disabled sub-user can still report:", code)
	}
	if code, _ := bob.do("GET", "/api/me", ""); code != 401 {
		t.Error("a disabled sub-user is still signed in:", code)
	}
	if code, _ := bob.do("POST", "/api/login", `{"username":"bob","password":"a long password"}`); code != 401 {
		t.Error("a disabled sub-user can sign in:", code)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", bobID), `{"active":true}`, nil)
	if code, _ := d.send(api.Report{}); code != 200 {
		t.Error("enabling again:", code)
	}
	w.admn.ok("DELETE", fmt.Sprintf("/api/admin/users/%d", bobID), "", nil)
	var left int
	w.s.db.QueryRow(`SELECT (SELECT count(*) FROM devices)+(SELECT count(*) FROM usage)+(SELECT count(*) FROM seen)`).Scan(&left)
	if left != 0 {
		t.Error("data of a deleted sub-user is still there:", left)
	}
	if code, _ := w.admn.do("DELETE", "/api/admin/users/1", ""); code != 404 {
		t.Error("the administrator deleted themselves:", code)
	}
}

// Who may deploy can get the command without an administrator, for devices of their own and no others.
func TestSubUsersAddTheirOwnDevices(t *testing.T) {
	w := newWorld(t)
	bob, bobID := w.sub("bob", `,"device_limit":2,`+see("own=uqad"))
	amy, amyID := w.sub("amy", `,"can_deploy":false`)
	type answer struct {
		Code, User     string
		Devices, Limit *int
	}
	may := func(b *browser, query string) bool {
		var me struct{ Deploy bool }
		b.ok("GET", "/api/me"+query, "", &me)
		return me.Deploy
	}
	if !may(w.admn, "") || !may(bob, "") || may(amy, "") || !may(w.admn, fmt.Sprint("?as=", bobID)) || may(w.admn, fmt.Sprint("?as=", amyID)) {
		t.Error("the panel is told something else than what the administrator has chosen")
	}

	var c answer
	for i, name := range []string{"laptop", "desktop"} {
		bob.ok("POST", "/api/deploy", "", &c)
		if c.User != "bob" || c.Devices == nil || c.Limit == nil || *c.Devices != i || *c.Limit != 2 {
			t.Errorf("before %s: %+v", name, c)
		}
		d, code, text := w.enroll(c.Code, name)
		if code != 200 {
			t.Fatal(code, text)
		}
		d.send(api.Report{Usage: []api.Call{w.call(i, "", "m", 5, 0)}})
	}
	var ds []deviceView
	if bob.ok("GET", "/api/devices", "", &ds); len(ds) != 2 || ds[0].Name != "laptop" || ds[1].Name != "desktop" {
		t.Errorf("%+v", ds)
	}
	w.admn.ok("GET", "/api/devices", "", &ds)
	for _, d := range ds {
		if d.Owner != "bob" {
			t.Errorf("%s belongs to %s", d.Name, d.Owner)
		}
	}
	old := c.Code
	if bob.ok("POST", "/api/deploy", "", &c); *c.Devices != 2 {
		t.Errorf("%+v", c)
	}
	if _, code, text := w.enroll(c.Code, "third"); code != 403 || !strings.Contains(text, "上限（2 台）") {
		t.Error("device limit:", code, text)
	}
	if _, code, _ := w.enroll(old, "third"); code != 400 {
		t.Error("the command before still works:", code)
	}

	// An administrator has no limit to be told about. Looking at the panel as somebody else changes nothing.
	var own answer
	if w.admn.ok("POST", "/api/deploy", "", &own); own.User != "boss" || own.Limit != nil {
		t.Errorf("%+v", own)
	}
	if code, _ := w.admn.do("POST", fmt.Sprint("/api/deploy?as=", bobID), ""); code != 403 {
		t.Error("a preview created a command:", code)
	}
	if code, _ := w.browser().do("POST", "/api/deploy", ""); code != 401 {
		t.Error("signed out:", code)
	}

	// Without the permission there is neither a new command, nor does one from before work.
	if code, _ := amy.do("POST", "/api/deploy", ""); code != 403 {
		t.Error("amy may not deploy:", code)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", bobID), `{"can_deploy":false,"device_limit":5}`, nil)
	if code, _ := bob.do("POST", "/api/deploy", ""); code != 403 || may(bob, "") {
		t.Error("bob may not deploy any more:", code)
	}
	if _, code, _ := w.enroll(c.Code, "third"); code != 403 {
		t.Error("the command outlived the permission:", code)
	}
}

// Installing again on the same machine must neither use up another place nor split its history.
func TestUninstallAndReinstall(t *testing.T) {
	w := newWorld(t)
	_, bob := w.sub("bob", `,"device_limit":1`)
	leave := func(d *dev) int {
		req, _ := http.NewRequest("POST", w.url+"/v1/leave", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+d.token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	type row struct {
		Name    string
		Active  bool
		Pending int
	}
	list := func() (out []row) { w.admn.ok("GET", "/api/devices", "", &out); return }

	d := w.device(bob, "ubuntu")
	d.send(api.Report{Usage: []api.Call{w.call(1, "", "m", 5, 0)}, Pending: 3})
	if code := leave(d); code != 200 {
		t.Fatal(code)
	}
	if l := list(); len(l) != 1 || l[0].Active || l[0].Pending != 0 {
		t.Errorf("after leaving: %+v", l)
	}
	if code, _ := d.send(api.Report{}); code != 401 || leave(d) != 401 {
		t.Error("the old token still works:", code)
	}

	again := w.device(bob, "ubuntu")
	if again.name != "ubuntu" || again.token == d.token {
		t.Errorf("%q", again.name)
	}
	again.send(api.Report{Usage: []api.Call{w.call(1, "", "m", 5, 0), w.call(2, "", "m", 7, 0)}})
	if l := list(); len(l) != 1 || !l[0].Active || l[0].Name != "ubuntu" {
		t.Errorf("after installing again: %+v", l)
	}
	var u struct {
		Total struct{ Calls, Input int64 }
	}
	w.admn.ok("GET", "/api/usage", "", &u)
	if u.Total.Calls != 2 || u.Total.Input != 12 {
		t.Errorf("%+v", u.Total)
	}

	// Somebody else's device of the same name is not touched.
	_, eve := w.sub("eve", "")
	if e := w.device(eve, "ubuntu"); e.name != "ubuntu" || len(list()) != 2 {
		t.Errorf("%q %+v", e.name, list())
	}
}

// A trial server that later gets a proper address must recognise its devices.
func TestTheSameDeviceEnrollsAgain(t *testing.T) {
	w := newWorld(t)
	_, bob := w.sub("bob", `,"device_limit":1`)
	_, eve := w.sub("eve", "")
	again := func(owner int64, held string) (r api.EnrollReply, code int) {
		var c struct{ Code string }
		w.admn.ok("POST", fmt.Sprintf("/api/admin/users/%d/deploy", owner), "", &c)
		h := sha256.Sum256([]byte(held))
		b, _ := json.Marshal(api.EnrollRequest{Code: c.Code, Name: "ubuntu", OS: "linux", Arch: "amd64", Previous: h[:]})
		res, err := http.Post(w.url+"/v1/enroll", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		json.NewDecoder(res.Body).Decode(&r)
		return r, res.StatusCode
	}
	d := w.device(bob, "ubuntu")
	d.send(api.Report{Usage: []api.Call{w.call(1, "", "m", 5, 0)}})
	var ds []struct {
		ID     int64
		Name   string
		Active bool
	}
	w.admn.ok("GET", "/api/devices", "", &ds)
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), `{"name":"desk"}`, nil)

	r, code := again(bob, d.token)
	if code != 200 || r.Device != "desk" || r.Token == "" || r.Token == d.token {
		t.Fatalf("%d %+v", code, r)
	}
	if code, _ := d.send(api.Report{}); code != 401 {
		t.Error("the old token still works:", code)
	}
	now := &dev{w, r.Token, r.Device}
	now.send(api.Report{Usage: []api.Call{w.call(1, "", "m", 5, 0), w.call(2, "", "m", 7, 0)}})
	var u struct {
		Rows []struct {
			Name  string
			Calls int64
		}
	}
	w.admn.ok("GET", "/api/usage?by=device", "", &u)
	if len(u.Rows) != 1 || u.Rows[0].Name != "desk" || u.Rows[0].Calls != 2 {
		t.Errorf("%+v", u.Rows)
	}
	// Knowing the hash is of no use to anybody else, and an unknown one changes nothing.
	if r, code := again(eve, r.Token); code != 200 || r.Device != "ubuntu" {
		t.Errorf("%d %+v", code, r)
	}
	if code, _ := now.send(api.Report{}); code != 200 {
		t.Error("somebody else took the device over:", code)
	}
	if _, code := again(bob, "made up"); code != 403 {
		t.Error("the limit of one device:", code)
	}
}

func TestUnknownUsageCanBeAssigned(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	d.send(api.Report{Usage: []api.Call{w.call(1, "", "gemini-4-neon", 100, 0)}})
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{w.call(2, "main", "gemini-4-neon", 200, 0)}})
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	if ds[0].Unknown != 100 || len(ds[0].Accounts) != 1 {
		t.Fatalf("%+v", ds)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), fmt.Sprintf(`{"unknown":%d}`, ds[0].Accounts[0].ID), nil)
	d.send(api.Report{Usage: []api.Call{w.call(3, "", "gemini-4-neon", 400, 0)}}) // the rest of the history arrives later
	var u struct{ Rows []usageRow }
	w.admn.ok("GET", "/api/usage?by=account", "", &u)
	if len(u.Rows) != 1 || u.Rows[0].Input != 700 || u.Rows[0].Calls != 3 {
		t.Errorf("%+v", u.Rows)
	}
	_, bob := w.sub("bob", "")
	w.device(bob, "vps").send(api.Report{Accounts: []api.Account{acct("bobs", true)}})
	w.admn.ok("GET", "/api/devices", "", &ds)
	if code, _ := w.admn.do("PUT", fmt.Sprintf("/api/admin/devices/%d", ds[0].ID), fmt.Sprintf(`{"unknown":%d}`, ds[1].Accounts[0].ID)); code != 404 {
		t.Error("usage was given to somebody else's account")
	}
}

// The server may be restarted, or updated, before anybody has opened the link.
func TestSetupLinkSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *Server {
		s, err := Open(Config{Data: dir, Log: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	first, err := s.Bootstrap(t.Context())
	if err != nil || first == "" {
		t.Fatal(first, err)
	}
	s.Close()
	s = open()
	defer s.Close()
	second, err := s.Bootstrap(t.Context())
	if err != nil || second == "" || second == first {
		t.Fatal(second, err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	use := func(token string) int {
		res, err := http.Post(srv.URL+"/api/link", "application/json", strings.NewReader(`{"token":"`+token+`","username":"boss","password":"correct horse"}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := use(first); code != 200 {
		t.Error("the link of the first start:", code)
	}
	if code := use(second); code == 200 {
		t.Error("a second administrator could be made with the other link")
	}
	if token, err := s.Bootstrap(t.Context()); token != "" || err != nil {
		t.Error("another link although there is an administrator:", err)
	}
}

func TestFallbackAccountOfADevice(t *testing.T) {
	w := newWorld(t)
	pc, ide := w.device(0, "pc"), w.device(0, "ide only")
	pc.send(api.Report{Accounts: []api.Account{acct("main", true), acct("side", true)}})
	ide.send(api.Report{Usage: []api.Call{w.call(1, "", "m", 5, 0)}})
	type view struct {
		ID, Unknown int64
		To          int64 `json:"unknown_to"`
		Tokens      int64 `json:"unknown_tokens"`
		Name        string
		Accounts    []choice
	}
	device := func() view {
		var ds []view
		w.admn.ok("GET", "/api/devices", "", &ds)
		return ds[1]
	}
	of := func(name string) int64 {
		for _, a := range device().Accounts {
			if a.Name == name {
				return a.ID
			}
		}
		t.Fatal(name)
		return 0
	}
	usage := func() string {
		var u struct {
			Rows []struct {
				Name  string
				Calls int64
			}
		}
		w.admn.ok("GET", "/api/usage?by=account", "", &u)
		m := map[string]int64{}
		for _, r := range u.Rows {
			m[r.Name] = r.Calls
		}
		return fmt.Sprint(m)
	}
	set := func(id int64) {
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", device().ID), fmt.Sprintf(`{"unknown":%d}`, id), nil)
	}
	if d := device(); d.To != 0 || d.Tokens != 5 {
		t.Errorf("%+v", d)
	}
	set(of("m***n@gmail.com"))
	ide.send(api.Report{Usage: []api.Call{w.call(2, "", "m", 5, 0)}}) // later usage follows
	if d := device(); d.To != of("m***n@gmail.com") || d.Tokens != 0 || usage() != "map[m***n@gmail.com:2]" {
		t.Errorf("%+v %s", d, usage())
	}
	set(of("s***e@gmail.com")) // somebody else uses the IDE now
	ide.send(api.Report{Usage: []api.Call{w.call(3, "", "m", 5, 0)}})
	if usage() != "map[m***n@gmail.com:2 s***e@gmail.com:1]" {
		t.Error(usage())
	}
	set(0)
	ide.send(api.Report{Usage: []api.Call{w.call(4, "", "m", 5, 0)}})
	if d := device(); d.To != 0 || d.Tokens != 5 || usage() != "map[m***n@gmail.com:2 s***e@gmail.com:1 未知账号:1]" {
		t.Errorf("%+v %s", d, usage())
	}
}

// How often devices report and ask for the quota is up to the administrator.
func TestPaceOfDevices(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	for _, x := range []struct {
		body string
		want api.Pace
		show pace
	}{
		{`{}`, api.Pace{Idle: 3600}, pace{0, "timed", 60}},
		{`{"quota_query":"used"}`, api.Pace{}, pace{0, "used", 60}},
		{`{"report_every":30}`, api.Pace{Every: 1800}, pace{30, "used", 60}},
		{`{"quota_idle":240}`, api.Pace{Every: 1800}, pace{30, "used", 240}},
		{`{"timezone":"Asia/Tokyo"}`, api.Pace{Every: 1800}, pace{30, "used", 240}},
		{`{"quota_query":"timed"}`, api.Pace{Every: 1800, Idle: 14400}, pace{30, "timed", 240}},
		{`{"quota_query":"off","report_every":0}`, api.Pace{NoPoll: true}, pace{0, "off", 240}},
	} {
		w.admn.ok("PUT", "/api/admin/settings", x.body, nil)
		if _, r := d.send(api.Report{}); r.Pace != x.want {
			t.Errorf("%s: devices are told %+v", x.body, r.Pace)
		}
		var st settings
		if w.admn.ok("GET", "/api/admin/settings", "", &st); st.pace != x.show {
			t.Errorf("%s: the panel shows %+v", x.body, st.pace)
		}
	}
	for _, body := range []string{`{"report_every":4}`, `{"report_every":-5}`, `{"report_every":1441}`, `{"quota_idle":0}`, `{"quota_idle":1441}`, `{"quota_query":""}`, `{"quota_query":"always"}`} {
		if code, _ := w.admn.do("PUT", "/api/admin/settings", body); code != 400 {
			t.Errorf("%s: %d", body, code)
		}
	}
	if p, _ := w.s.pace(context.Background()); p != (pace{0, "off", 240}) {
		t.Errorf("%+v", p)
	}
	report := api.Report{Accounts: []api.Account{acct("main", true)}, Quota: w.gauges("main", w.now.Add(-time.Hour), .5, .5, .5, .5)}
	if _, r := d.send(report); r.QuotaAt[key("main")] != w.now.Add(-time.Hour).Unix() {
		t.Errorf("%+v", r)
	}
}

func TestIdleDevicesDoNotAskAtTheSameTime(t *testing.T) {
	w := newWorld(t)
	main, both, side := api.Report{Accounts: []api.Account{acct("main", true)}}, api.Report{Accounts: []api.Account{acct("main", true), acct("side", true)}}, api.Report{Accounts: []api.Account{acct("side", true), acct("main", false)}}
	a, b, c, d := w.device(0, "a"), w.device(0, "b"), w.device(0, "c"), w.device(0, "d")
	idle := func() (out [4]int64) {
		for range 2 {
			for i, x := range []struct {
				*dev
				api.Report
			}{{a, main}, {b, main}, {c, both}, {d, side}} {
				if x.dev != nil {
					_, r := x.send(x.Report)
					out[i] = r.Idle / 60
				}
			}
		}
		return
	}
	if got := idle(); got != [4]int64{60, 70, 80, 70} { // d only has company in c
		t.Error(got)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"report_every":90}`, nil)
	if got := idle(); got != [4]int64{90, 100, 110, 100} {
		t.Error("nobody has to ask more often than it reports:", got)
	}
	a = nil // goes offline, and the next one takes over
	w.now = w.now.Add(20 * time.Minute)
	if got := idle(); got != [4]int64{0, 90, 100, 100} {
		t.Error(got)
	}
}

// SQLite needs temporary files for large results. A container with a read-only file system has
// no directory for them.
func TestNoPlaceForTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SQLITE_TMPDIR", "")
	t.Setenv("TMPDIR", filepath.Join(dir, "missing"))
	t.Setenv("TMP", filepath.Join(dir, "missing"))
	t.Setenv("TEMP", filepath.Join(dir, "missing"))
	s, err := Open(Config{Data: dir, Log: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := os.Getenv("SQLITE_TMPDIR"); got != dir {
		t.Errorf("temporary files go to %q", got)
	}
}

func TestSignIn(t *testing.T) {
	w := newWorld(t)
	b := w.browser()
	if code, _ := b.do("POST", "/api/login", `{"username":"boss","password":"wrong"}`); code != 401 {
		t.Error(code)
	}
	b.ok("POST", "/api/login", `{"username":"BOSS","password":"correct horse"}`, nil)
	b.ok("GET", "/api/me", "", nil)
	if code, _ := b.do("POST", "/api/password", `{"old":"correct horse","new":"short"}`); code != 400 {
		t.Error("short password accepted")
	}
	b.ok("POST", "/api/password", `{"old":"correct horse","new":"battery staple"}`, nil)
	b.ok("GET", "/api/me", "", nil)
	if code, _ := w.admn.do("GET", "/api/me", ""); code != 401 {
		t.Error("other sessions must end when the password changes")
	}
	b.ok("POST", "/api/logout", "", nil)
	if code, _ := b.do("GET", "/api/me", ""); code != 401 {
		t.Error("still signed in after signing out")
	}
	for range 6 {
		b.do("POST", "/api/login", `{"username":"boss","password":"guess"}`)
	}
	if code, text := b.do("POST", "/api/login", `{"username":"boss","password":"battery staple"}`); code != 429 {
		t.Error("guessing is not slowed down:", code, text)
	}
	w.now = w.now.Add(20 * time.Minute)
	b.ok("POST", "/api/login", `{"username":"boss","password":"battery staple"}`, nil)
	if tok, err := w.s.Bootstrap(context.Background()); tok != "" || err != nil {
		t.Error("a second administrator could be created:", tok, err)
	}
	token, err := w.s.ResetLink(context.Background(), "boss")
	if err != nil {
		t.Fatal(err)
	}
	b.ok("POST", "/api/link", `{"token":"`+token+`","username":"ignored","password":"after the reset"}`, nil)
	if code, _ := b.do("POST", "/api/link", `{"token":"`+token+`","password":"second use ..."}`); code != 400 {
		t.Error("a link worked twice")
	}
	b.ok("POST", "/api/login", `{"username":"boss","password":"after the reset"}`, nil)
}

// A page that is still open after an upgrade has to notice that its files are out of date.
func TestAnswersNameTheRelease(t *testing.T) {
	w := newWorld(t)
	head := func(path, name string) (string, string) {
		res, err := w.admn.c.Get(w.url + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.Header.Get(name), res.Header.Get("Cache-Control")
	}
	tag, _ := head("/api/me", "X-Panel")
	file, cache := head("/app.js", "ETag")
	if tag == "" || file != `"`+tag+`"` || cache != "no-cache" {
		t.Errorf("answers say %q, the files %s, %s", tag, file, cache)
	}
}

func TestProxyAndCrossSite(t *testing.T) {
	w := newWorld(t)
	req := httptest.NewRequest("GET", "/", nil)
	ip := func(remote, xff string) string {
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-For", xff)
		return w.s.clientIP(req).String()
	}
	if got := ip("127.0.0.1:1", "6.6.6.6, 203.0.113.9"); got != "203.0.113.9" {
		t.Error("behind the proxy:", got)
	}
	if got := ip("198.51.100.1:1", "203.0.113.9"); got != "198.51.100.1" {
		t.Error("header from a stranger was believed:", got)
	}
	r, _ := http.NewRequest("POST", w.url+"/api/logout", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if res, _ := w.admn.c.Do(r); res.StatusCode != 403 {
		t.Error("cross-site request:", res.Status)
	}
	w.admn.ok("GET", "/api/me", "", nil)
	r, _ = http.NewRequest("GET", w.url+"/install.sh", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "meter.example.com")
	res, _ := http.DefaultClient.Do(r)
	b, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(b), "server='https://meter.example.com'") {
		t.Errorf("%s", b)
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		c := exec.Command(sh, "-n")
		c.Stdin = bytes.NewReader(b)
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("install.sh: %s", out)
		}
	}
	// Only a server that was started for a trial tells its devices to accept clear text.
	for _, on := range []bool{false, true} {
		w.s.cfg.AllowHTTP = on
		for _, name := range []string{"/install.sh", "/install.ps1"} {
			res, err := http.Get(w.url + name)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if strings.Contains(string(b), "--allow-http") != on {
				t.Errorf("%s with AllowHTTP=%v: %s", name, on, b)
			}
		}
	}
	r, _ = http.NewRequest("GET", w.url+"/install.sh", nil)
	r.Header.Set("X-Forwarded-Host", "x';rm -rf ~;'")
	if res, _ := http.DefaultClient.Do(r); res.StatusCode != 400 {
		t.Error("shell injection through the host name:", res.Status)
	}
}

// A device is only told to update if there is a newer client, whatever version the server has.
func TestVersionOfTheClient(t *testing.T) {
	w := newWorld(t)
	clientVersion = "0.2.10"
	defer func() { clientVersion = "" }()
	d := w.device(0, "pc")
	for version, outdated := range map[string]bool{
		"0.2.9": true, "0.2.10": false, "0.2.11": false, "0.3.0": false, "1": false, "0.1.99": true, "0.2": true, "dev": true, "0.2.10-rc1": true, "": false,
	} {
		d.send(api.Report{Client: api.Client{Version: version}})
		var ds []deviceView
		if w.admn.ok("GET", "/api/devices", "", &ds); ds[0].Version != version || ds[0].Outdated != outdated {
			t.Errorf("%q: %+v", version, ds[0])
		}
	}
	if _, text := w.browser().do("GET", "/dl/manifest.json", ""); !strings.Contains(text, `"version":"0.2.10"`) {
		t.Error(text)
	}
	if _, text := w.browser().do("GET", "/install.sh", ""); !strings.Contains(text, "客户端 0.2.10，") {
		t.Error(text[:200])
	}
	if clientVersion = ""; offered() != api.Version { // built without build.sh
		t.Error(offered())
	}
}
