package server

import (
	"context"
	"encoding/json"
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
