package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// inbox stands in for a chat service.
type inbox struct {
	sync.Mutex
	got    []string
	status int
	answer string
	url    string
}

func newInbox(t *testing.T) *inbox {
	b := &inbox{status: 200, answer: "{}"}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.Lock()
		defer b.Unlock()
		x, _ := io.ReadAll(r.Body)
		b.got = append(b.got, r.URL.RequestURI()+" "+string(x))
		w.WriteHeader(b.status)
		io.WriteString(w, b.answer)
	}))
	t.Cleanup(s.Close)
	b.url = s.URL
	return b
}

func (b *inbox) take() []string {
	b.Lock()
	defer b.Unlock()
	g := b.got
	b.got = nil
	return g
}

func events(got []string) string {
	var out []string
	for _, g := range got {
		var m message
		_, body, _ := strings.Cut(g, " ")
		json.Unmarshal([]byte(body), &m)
		out = append(out, fmt.Sprintf("%s:%s:%g", m.Event, m.Bucket, m.Threshold))
	}
	return strings.Join(out, " ")
}

func (w *world) week(d *dev, name string, remaining float64, reset time.Time) {
	d.send(api.Report{Accounts: []api.Account{acct(name, true)}, Quota: []api.Reading{{Acct: key(name), Bucket: "gemini-weekly", Window: "weekly", Remaining: remaining, ResetAt: reset.Unix(), At: w.now.Unix()}}})
	w.s.hooks.deliver(context.Background())
}

func TestThresholdsFireOncePerWindow(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	d := w.device(0, "pc")
	reset := w.now.Add(48 * time.Hour)
	w.week(d, "main", .8, reset)
	w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`/x?k=1","thresholds":[10,50,30,30],"on_reset":true}`, nil)
	step := func(remaining float64, want string) {
		t.Helper()
		w.now = w.now.Add(time.Minute)
		w.week(d, "main", remaining, reset)
		if got := events(in.take()); got != want {
			t.Errorf("at %g: got %q, want %q", remaining, got, want)
		}
	}
	step(.6, "")
	step(.5, "quota_low:gemini-weekly:50")
	step(.45, "")
	step(.05, "quota_low:gemini-weekly:10") // passed 30 and 10 at once: one message
	step(.04, "")
	w.now = reset.Add(time.Minute) // nobody uses agy, so there is no new reading
	w.s.hooks.evaluate(context.Background(), true)
	w.s.hooks.deliver(context.Background())
	if got := events(in.take()); got != "quota_reset:gemini-weekly:0" {
		t.Errorf("reset: %q", got)
	}
	w.s.hooks.evaluate(context.Background(), true)
	w.s.hooks.deliver(context.Background())
	if got := in.take(); len(got) != 0 {
		t.Errorf("reset was announced twice: %v", got)
	}
	reset = w.now.Add(7 * 24 * time.Hour)
	step(.29, "quota_low:gemini-weekly:30")
}

// When Google resets a quota, its window goes on. That is told all the same, and thresholds count
// again.
func TestResetsWithinAWindow(t *testing.T) {
	type at struct {
		left  float64
		after time.Duration
		want  string
	}
	const low, again = "quota_low:gemini-weekly:30", "quota_reset:gemini-weekly:0"
	for name, x := range map[string]struct {
		thresholds string
		steps      []at
	}{
		"back to all":            {"30,10", []at{{.25, 0, low}, {1, time.Second, ""}, {1, time.Minute, again}, {1, time.Hour, ""}, {.98, time.Minute, ""}, {.29, time.Hour, low}, {.09, time.Hour, "quota_low:gemini-weekly:10"}}},
		"in use meanwhile":       {"30,10", []at{{.25, 0, low}, {.72, time.Minute, ""}, {.65, time.Minute, again}, {.3, time.Hour, low}}},
		"even below a threshold": {"80,30", []at{{.25, 0, low}, {.75, time.Minute, ""}, {.74, time.Minute, again + " quota_low:gemini-weekly:80"}, {.29, time.Hour, low}}},
		"something is back":      {"30,10", []at{{.25, 0, low}, {.45, time.Minute, ""}, {.45, time.Hour, ""}, {.28, time.Minute, ""}, {.65, time.Hour, ""}, {.65, time.Hour, ""}, {.26, time.Minute, ""}}},
		"only for some seconds":  {"30,10", []at{{.25, 0, low}, {.9, time.Hour, ""}, {.25, 5 * time.Second, ""}, {.9, time.Hour, ""}, {.24, 5 * time.Second, ""}}},
		"a high threshold":       {"98", []at{{.97, 0, "quota_low:gemini-weekly:98"}, {.97, time.Hour, ""}, {.96, time.Hour, ""}, {1, time.Hour, ""}, {1, time.Hour, ""}}},
		"a threshold of 85":      {"85", []at{{.8, 0, "quota_low:gemini-weekly:85"}, {.97, time.Hour, ""}, {.96, time.Minute, again}, {.85, time.Hour, "quota_low:gemini-weekly:85"}}},
		"used up":                {"30,0", []at{{0, 0, "quota_low:gemini-weekly:0"}, {.39, time.Hour, ""}, {.39, time.Hour, ""}, {.99, time.Hour, ""}, {.99, time.Hour, again}}},
	} {
		w, in := newWorld(t), newInbox(t)
		d, reset := w.device(0, "pc"), w.now.Add(100*time.Hour)
		w.week(d, "main", .99, reset)
		w.plan("m***n@gmail.com", "pro")
		w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[`+x.thresholds+`],"on_reset":true}`, nil)
		for i, s := range x.steps {
			w.now = w.now.Add(s.after)
			end := reset
			if s.left == 1 {
				end = time.Unix(0, 0) // the client leaves it out
			}
			w.week(d, "main", s.left, end)
			w.s.hooks.evaluate(context.Background(), true)
			w.s.hooks.deliver(context.Background())
			if got := events(in.take()); got != s.want {
				t.Errorf("%s, step %d, %g left: told %q, want %q", name, i+1, s.left, got, s.want)
			}
		}
		if g := w.pools(w.admn, "").Pools[0].gauge("gemini-weekly"); g.ResetAt != reset.Unix() || g.From != reset.Unix()-7*86400 {
			t.Errorf("%s: the window is %+v", name, g)
		}
	}
}

func TestMessageText(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	d := w.device(0, "pc")
	w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[20],"on_reset":false}`, nil)
	w.week(d, "main", .194, w.now.Add(78*time.Hour))
	got := in.take()
	if len(got) != 1 || !strings.Contains(got[0], "额度偏低：m***n@gmail.com") || !strings.Contains(got[0], "Gemini 每周额度剩余 19.4%，将在 3 天 6 小时后重置（12月27日 02:00）。") {
		t.Error(got)
	}
	for name, want := range map[string]string{
		"feishu": `/ {"content":{"text":"T\nB"},"msg_type":"text"}`, "dingtalk": `/ {"msgtype":"text","text":{"content":"T\nB"}}`, "wecom": `/ {"msgtype":"text","text":{"content":"T\nB"}}`,
		"slack": `/ {"text":"T\nB"}`, "discord": `/ {"content":"**T**\nB"}`, "bark": `/ {"body":"B","group":"agy-meter","title":"T"}`, "ntfy": `/?title=T B`,
	} {
		if err := w.s.hooks.send(context.Background(), &webhook{Kind: name, URL: in.url + "/"}, true, message{Title: "T", Text: "B"}); err != nil {
			t.Error(name, err)
		}
		if got := in.take(); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if err := w.s.hooks.send(context.Background(), &webhook{Kind: "telegram", URL: in.url + "/bot1/sendMessage?chat_id=-5"}, true, message{Title: "T", Text: "B"}); err != nil {
		t.Error(err)
	}
	if got := in.take(); got[0] != `/bot1/sendMessage {"chat_id":"-5","text":"T\nB"}` {
		t.Error(got)
	}
	in.answer = `{"errcode":310000,"errmsg":"keywords not in content"}`
	if err := w.s.hooks.send(context.Background(), &webhook{Kind: "dingtalk", URL: in.url}, true, message{}); err == nil {
		t.Error("a rejection inside a 200 answer went unnoticed")
	}
}

func TestSubUserWebhooks(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	bob, bobID := w.sub("bob", "")
	amy, _ := w.sub("amy", "")
	w.s.hooks.public = w.s.hooks.any // the test inbox is on this machine
	hers, his := w.device(0, "adminpc"), w.device(bobID, "vps")

	var h struct{ ID int64 }
	bob.ok("POST", "/api/webhooks", `{"name":"mine","kind":"json","url":"`+in.url+`/secret-token","thresholds":[50],"on_reset":true}`, &h)
	path := fmt.Sprintf("/api/webhooks/%d", h.ID)
	_, list := bob.do("GET", "/api/webhooks", "")
	if strings.Contains(list, "secret-token") {
		t.Error("the address with its token is sent back to the browser")
	}
	for _, b := range []*browser{amy, w.admn} {
		if code, _ := b.do("PUT", path, `{"name":"x"}`); code != 404 {
			t.Error("changed somebody else's webhook:", code)
		}
		if code, _ := b.do("POST", path+"/test", ""); code != 404 {
			t.Error("tested somebody else's webhook:", code)
		}
		if code, _ := b.do("DELETE", path, ""); code != 404 {
			t.Error("deleted somebody else's webhook:", code)
		}
		if _, l := b.do("GET", "/api/webhooks", ""); l != "[]" {
			t.Error("sees somebody else's webhook:", l)
		}
	}
	if code, _ := w.admn.do("GET", fmt.Sprintf("/api/webhooks?as=%d", bobID), ""); code != 403 {
		t.Error("the preview shows personal webhooks:", code)
	}
	// Saving the form without touching the address keeps it.
	bob.ok("PUT", path, `{"name":"renamed","kind":"json","url":"`+hideURL(in.url+"/secret-token")+`","thresholds":[50,20],"on_reset":true}`, nil)
	bob.ok("POST", path+"/test", "", nil)
	if got := in.take(); len(got) != 1 || !strings.HasPrefix(got[0], "/secret-token ") {
		t.Error(got)
	}

	reset := w.now.Add(48 * time.Hour)
	w.week(hers, "main", .1, reset)
	if got := in.take(); len(got) != 0 {
		t.Error("told about a pool he may not see:", got)
	}
	w.week(his, "bobs", .4, reset)
	if got := events(in.take()); got != "quota_low:gemini-weekly:50" {
		t.Error(got)
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", bobID), "{"+see("own=uad")+"}", nil)
	w.now = w.now.Add(time.Minute)
	w.week(his, "bobs", .1, reset)
	if got := in.take(); len(got) != 0 {
		t.Error("still notified after the permission was taken away:", got)
	}
	if code, _ := bob.do("POST", "/api/webhooks", `{"name":"n","kind":"json","url":"https://example.com","thresholds":[1]}`); code != 403 {
		t.Error("created without permission:", code)
	}
}

func TestSubUsersCannotReachPrivateNetworks(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	bob, _ := w.sub("bob", "")
	var h struct{ ID int64 }
	for _, u := range []string{in.url, strings.Replace(in.url, "127.0.0.1", "localhost", 1), strings.Replace(in.url, "127.0.0.1", "[::ffff:127.0.0.1]", 1), "http://192.168.1.1/", "http://169.254.169.254/latest/meta-data"} {
		bob.ok("POST", "/api/webhooks", `{"name":"probe","kind":"json","url":"`+u+`","thresholds":[1]}`, &h)
		if code, text := bob.do("POST", fmt.Sprintf("/api/webhooks/%d/test", h.ID), ""); code != 400 || !strings.Contains(text, "内网") {
			t.Errorf("%s: %d %s", u, code, text)
		}
	}
	if got := in.take(); len(got) != 0 {
		t.Error("the request got through:", got)
	}
	w.admn.ok("POST", "/api/webhooks", `{"name":"lan","kind":"json","url":"`+in.url+`","thresholds":[1]}`, &h)
	w.admn.ok("POST", fmt.Sprintf("/api/webhooks/%d/test", h.ID), "", nil) // administrators may
	for addr, ok := range map[string]bool{"8.8.8.8:443": true, "[2001:4860:4860::8888]:443": true, "198.18.0.5:443": true, "10.1.2.3:80": false, "172.31.0.1:80": false, "100.64.0.1:80": false,
		"127.0.0.1:80": false, "0.0.0.0:80": false, "169.254.1.1:80": false, "[::1]:80": false, "[::]:80": false, "[fd00::1]:80": false, "[fe80::1]:80": false, "[::ffff:10.0.0.1]:80": false, "[64:ff9b::a00:1]:80": false, "224.0.0.1:80": false} {
		if err := publicOnly("tcp", addr, nil); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
	bob.ok("POST", "/api/webhooks", `{"name":"dns","kind":"json","url":"http://no-such-host.invalid/","thresholds":[1]}`, &h)
	if _, text := bob.do("POST", fmt.Sprintf("/api/webhooks/%d/test", h.ID), ""); !strings.Contains(text, "无法连接到该地址") || strings.Contains(text, "lookup") {
		t.Error("the error describes the private network:", text)
	}
	redirect := httptest.NewServer(http.RedirectHandler("http://127.0.0.1:1/", http.StatusFound))
	defer redirect.Close()
	if err := w.s.hooks.send(context.Background(), &webhook{Kind: "json", URL: redirect.URL}, true, message{}); err == nil || !strings.Contains(err.Error(), "302") {
		t.Error("redirects must not be followed:", err)
	}
	for _, bad := range []string{`"url":"file:///etc/passwd","kind":"json","thresholds":[1]`, `"url":"https://x","kind":"nope","thresholds":[1]`, `"url":"https://x","kind":"json","thresholds":[]`,
		`"url":"https://x","kind":"json","thresholds":[100]`, `"url":"https://api.telegram.org/bot1/sendMessage","kind":"telegram","thresholds":[1]`} {
		if code, _ := bob.do("POST", "/api/webhooks", `{"name":"n",`+bad+`}`); code != 400 {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestDeliveryRetries(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	d := w.device(0, "pc")
	w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[50]}`, nil)
	in.status = 503
	w.week(d, "main", .4, w.now.Add(48*time.Hour))
	if n := len(in.take()); n != 1 {
		t.Fatal(n)
	}
	w.s.hooks.deliver(context.Background())
	if n := len(in.take()); n != 0 {
		t.Error("retried without waiting")
	}
	var hs []webhook
	w.admn.ok("GET", "/api/webhooks", "", &hs)
	if !strings.Contains(hs[0].LastError, "503") {
		t.Errorf("%+v", hs)
	}
	in.status = 200
	w.now = w.now.Add(2 * time.Minute)
	w.s.hooks.deliver(context.Background())
	if n := len(in.take()); n != 1 {
		t.Error("not retried:", n)
	}
	w.admn.ok("GET", "/api/webhooks", "", &hs)
	if hs[0].LastError != "" {
		t.Errorf("%+v", hs)
	}
	in.status = 500
	for i := range 40 {
		w.now = w.now.Add(time.Hour)
		w.week(d, fmt.Sprintf("n%d", i), .4, w.now.Add(48*time.Hour))
	}
	w.admn.ok("GET", "/api/webhooks", "", &hs)
	if hs[0].Active {
		t.Error("a webhook that always fails must switch itself off")
	}
}

func TestFamilyIsAnnouncedOnce(t *testing.T) {
	w, in := newWorld(t), newInbox(t)
	a, b := w.device(0, "a"), w.device(0, "b")
	g := w.gauges("one", w.now, .9, .9, .9, .9)
	send := func(remaining float64) {
		for i, d := range []*dev{a, b} {
			name := []string{"one", "two"}[i]
			q := append([]api.Reading(nil), g...)
			for j := range q {
				q[j].Acct, q[j].Remaining, q[j].At = key(name), remaining, w.now.Unix()
			}
			d.send(api.Report{Accounts: []api.Account{acct(name, true)}, Quota: q})
		}
		w.s.hooks.deliver(context.Background())
	}
	send(.9)
	w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[20],"buckets":["gemini-5h"]}`, nil)
	w.now = w.now.Add(time.Minute)
	send(.1) // two accounts that share one quota, not merged yet
	if got := events(in.take()); got != "quota_low:gemini-5h:20" {
		t.Error(got)
	}
}

// Until a message arrives, more than an hour can pass. Whoever has lost their rights by then does
// not get it any more.
func TestRightsAreCheckedAtEveryAttempt(t *testing.T) {
	for _, x := range []struct{ name, change, want string }{
		{"as before", see("own=uqad group=q"), "quota_low:gemini-weekly:50 quota_low:gemini-weekly:50"},
		{"without the group", see("own=uqad"), "quota_low:gemini-weekly:50"},
		{"without any quota", see("own=uad group=uad"), ""},
		{"switched off", `"active":false`, ""},
		{"with other names", see("own=uqad group=q"), "quota_low:gemini-weekly:50 quota_low:gemini-weekly:50"},
		{"in one pool", see("own=uqad group=q"), "quota_low:gemini-weekly:50 quota_low:gemini-weekly:50"},
	} {
		w, in := newWorld(t), newInbox(t)
		w.s.hooks.public = w.s.hooks.any
		bob, id := w.sub("bob", ","+see("own=uqad group=q"))
		hers, his := w.device(0, "pc"), w.device(id, "vps") // both belong to the same group
		bob.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[50]}`, nil)
		in.status = 503
		w.week(hers, "main", .4, w.now.Add(48*time.Hour))
		w.week(his, "bobs", .3, w.now.Add(50*time.Hour))
		if n := len(in.take()); n != 2 {
			t.Fatalf("%s: %d attempts", x.name, n)
		}
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", id), "{"+x.change+"}", nil)
		v := w.pools(w.admn, "")
		main, bobs := v.Pools[0].ID, v.Pools[1].ID
		switch x.name {
		case "with other names":
			w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", main), `{"name":"family"}`, nil)
		case "in one pool":
			w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", main), fmt.Sprintf(`{"into":%d}`, bobs), nil)
		}
		in.status = 200
		w.now = w.now.Add(2 * time.Minute)
		w.s.hooks.deliver(context.Background())
		got := in.take()
		if events(got) != x.want {
			t.Errorf("%s: %q, want %q", x.name, events(got), x.want)
		}
		if strings.Contains(fmt.Sprint(got), "pool_id") {
			t.Errorf("%s: more than there used to be: %s", x.name, got)
		}
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", id), "{"+see("own=uqad group=q")+`,"active":true}`, nil)
		w.now = w.now.Add(24 * time.Hour)
		w.s.hooks.deliver(context.Background())
		if got := in.take(); len(got) != 0 {
			t.Errorf("%s: it came back later: %s", x.name, got)
		}
	}
}

// Accounts of one quota get together, and what was told about it is not told again.
func TestRemindersFollowThePools(t *testing.T) {
	for _, x := range []struct{ way, into string }{{"merged", "one"}, {"merged", "two"}, {"moved", "one"}, {"moved", "two"}} {
		w, in := newWorld(t), newInbox(t)
		devs := map[string]*dev{"one": w.device(0, "a"), "two": w.device(0, "b")}
		reset := w.now.Add(48 * time.Hour)
		step := func(name string, remaining float64, reset time.Time, want string) {
			t.Helper()
			w.now = w.now.Add(time.Minute)
			w.week(devs[name], name, remaining, reset)
			w.s.hooks.evaluate(context.Background(), true)
			w.s.hooks.deliver(context.Background())
			if got := events(in.take()); got != want {
				t.Errorf("%s into %s, %s at %g: %q, want %q", x.way, x.into, name, remaining, got, want)
			}
		}
		join := func(name, into string) {
			t.Helper()
			var as []account
			w.admn.ok("GET", "/api/accounts", "", &as)
			ids, pools := map[string]int64{}, map[string]int64{}
			for _, a := range as {
				ids[a.Email], pools[a.Email] = a.ID, a.Pool
			}
			name, into = acct(name, true).Email, acct(into, true).Email
			if x.way == "merged" {
				w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", pools[name]), fmt.Sprintf(`{"into":%d}`, pools[into]), nil)
			} else {
				w.admn.ok("PUT", fmt.Sprintf("/api/admin/accounts/%d", ids[name]), fmt.Sprintf(`{"pool":%d}`, pools[into]), nil)
			}
		}
		other := map[string]string{"one": "two", "two": "one"}[x.into]
		step("one", .9, reset, "")
		step("two", .9, reset, "")
		v := w.pools(w.admn, "")
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", v.Pools[1].ID), fmt.Sprintf(`{"apart":%d}`, v.Pools[0].ID), nil) // or only one of them is told about
		w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[50,20,5],"on_reset":true}`, nil)
		step("one", .4, reset, "quota_low:gemini-weekly:50")
		step("two", .15, reset, "quota_low:gemini-weekly:20")
		join(other, x.into)
		step("two", .15, reset, "")
		step("one", .14, reset, "")
		step("two", .04, reset, "quota_low:gemini-weekly:5")
		w.now = reset
		step("one", .9, reset.Add(7*24*time.Hour), "quota_reset:gemini-weekly:0")
	}

	// An account that had another quota before says nothing about the one it shares now.
	w, in := newWorld(t), newInbox(t)
	a, b := w.device(0, "a"), w.device(0, "b")
	w.week(a, "one", .9, w.now.Add(30*time.Hour))
	w.admn.ok("POST", "/api/webhooks", `{"name":"h","kind":"json","url":"`+in.url+`","thresholds":[50],"on_reset":true}`, nil)
	w.now = w.now.Add(time.Minute)
	w.week(a, "one", .1, w.now.Add(30*time.Hour))
	w.now = w.now.Add(time.Minute)
	reset := w.now.Add(60 * time.Hour)
	w.week(b, "two", .9, reset)
	if got := events(in.take()); got != "quota_low:gemini-weekly:50" {
		t.Error(got)
	}
	v := w.pools(w.admn, "")
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", v.Pools[0].ID), fmt.Sprintf(`{"into":%d}`, v.Pools[1].ID), nil)
	w.s.hooks.evaluate(context.Background(), true)
	w.s.hooks.deliver(context.Background())
	if got := events(in.take()); got != "" {
		t.Error("told about another quota:", got)
	}
	w.now = w.now.Add(time.Minute)
	w.week(b, "two", .4, reset)
	if got := events(in.take()); got != "quota_low:gemini-weekly:50" {
		t.Errorf("not told about the shared one: %q", got)
	}
}
