package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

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
	path := "/api/admin/deploy"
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
	eve, eveID := w.sub("eve", `,"group":2,"scope":"group"`)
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
	_ = eveID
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
