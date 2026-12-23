package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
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
