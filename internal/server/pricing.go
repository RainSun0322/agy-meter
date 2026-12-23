package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Some models charge more per token for long prompts. Calls are therefore counted
// separately by prompt size; these are the limits that price lists use.
var tierFloor = [...]int64{0, 100_000, 200_000, 272_000}

func tierOf(prompt int64) int {
	t := 0
	for i, f := range tierFloor {
		if i > 0 && prompt > f {
			t = i
		}
	}
	return t
}

// rate is US dollars per million tokens.
type rate struct {
	Input      float64 `json:"input"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
	Output     float64 `json:"output"`
}

type price struct {
	Model  string `json:"model"`
	Source string `json:"source"` // custom beats auto and builtin
	From   int64  `json:"from"`   // applies to calls from this time on
	Over   int64  `json:"over"`   // applies to prompts larger than this
	rate
}

const newYear2027 = 1798761600

// builtin was taken from the providers' own price pages on 2026-12-23 and lets the
// server work without internet access. Implicit caching has no write price, so
// cache writes of Gemini models count as plain input.
var builtin = []price{
	{"gemini-4-neon", "builtin", 0, 0, rate{3, .15, 3, 15}},
	{"gemini-4-carbon", "builtin", 0, 0, rate{4, .2, 4, 20}},
	{"gemini-helium", "builtin", 0, 0, rate{1.5, .075, 1.5, 7.5}},
	{"gemini-4-hydrogen", "builtin", 0, 0, rate{1.5, .075, 1.5, 7.5}},
	{"gemini-3-8-flash", "builtin", 0, 0, rate{.75, .075, .75, 3.75}},
	{"gemini-3-8-flash", "builtin", newYear2027, 0, rate{1.5, .15, 1.5, 7.5}},
	{"gemini-3-6-flash", "builtin", 0, 0, rate{.75, .075, .75, 3.75}},
	{"gemini-3-6-flash", "builtin", newYear2027, 0, rate{1.5, .15, 1.5, 7.5}},
	{"gemini-3-1-pro", "builtin", 0, 0, rate{2, .2, 2, 12}},
	{"gemini-3-1-pro", "builtin", 0, 200_000, rate{4, .4, 4, 18}},
	{"gemini-3-flash", "builtin", 0, 0, rate{.5, .05, .5, 3}},
	{"gemini-3-5-flash-lite", "builtin", 0, 0, rate{.3, .03, .3, 2.5}},
	{"gemini-3-1-flash-lite", "builtin", 0, 0, rate{.25, .025, .25, 1.5}},
	{"gemini-pro-orchestrator-neon", "builtin", 0, 0, rate{3, .15, 3, 15}},
	{"gemini-pro-orchestrator", "builtin", 0, 0, rate{4, .2, 4, 20}},
	{"claude-opus-5-5", "builtin", 0, 0, rate{4, .2, 5, 20}},
	{"claude-sonnet-5-5", "builtin", 0, 0, rate{2, .1, 2.5, 10}},
}

// priceBook answers what a token cost at a given time.
type priceBook struct {
	sync.RWMutex
	rows map[string][]price
}

func (s *Server) loadPrices() (*priceBook, error) {
	err := s.tx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM prices WHERE source='builtin'`); err != nil {
			return err
		}
		for _, p := range builtin {
			if err := putPrice(tx, p); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	b := &priceBook{}
	return b, b.reload(s.db)
}

func putPrice(tx *sql.Tx, p price) error {
	_, err := tx.Exec(`INSERT OR REPLACE INTO prices VALUES(?,?,?,?,?,?,?,?)`, p.Model, p.Source, p.From, p.Over, p.Input, p.CacheRead, p.CacheWrite, p.Output)
	return err
}

func (b *priceBook) reload(db *sql.DB) error {
	rows, err := db.Query(`SELECT model,source,from_ts,over,input,cache_read,cache_write,output FROM prices ORDER BY model,from_ts,over`)
	if err != nil {
		return err
	}
	defer rows.Close()
	m := map[string][]price{}
	for rows.Next() {
		var p price
		if err := rows.Scan(&p.Model, &p.Source, &p.From, &p.Over, &p.Input, &p.CacheRead, &p.CacheWrite, &p.Output); err != nil {
			return err
		}
		m[p.Model] = append(m[p.Model], p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	b.Lock()
	b.rows = m
	b.Unlock()
	return nil
}

var rank = map[string]int{"builtin": 1, "auto": 2, "custom": 3}

// models lists everything there is a price for.
func (b *priceBook) models() []string {
	b.RLock()
	defer b.RUnlock()
	return slices.Collect(maps.Keys(b.rows))
}

// at returns the price of a model for prompts of a tier at time t. A custom price
// wins from its start; otherwise the most recent known price applies.
func (b *priceBook) at(model string, t int64, tier int) (price, bool) {
	b.RLock()
	defer b.RUnlock()
	for _, name := range aliases(model) {
		var best price
		found := false
		better := func(p price) bool {
			if !found {
				return true
			}
			if c, d := p.Source == "custom", best.Source == "custom"; c != d {
				return c
			}
			if p.From != best.From {
				return p.From > best.From
			}
			if p.Source != best.Source {
				return rank[p.Source] > rank[best.Source]
			}
			return p.Over > best.Over
		}
		for _, p := range b.rows[name] {
			if p.From <= t && p.Over <= tierFloor[tier] && better(p) {
				best, found = p, true
			}
		}
		if found {
			return best, true
		}
	}
	return price{}, false
}

// changes lists the times within (from, to) at which some price changes.
func (b *priceBook) changes(from, to int64) []int64 {
	b.RLock()
	defer b.RUnlock()
	seen := map[int64]bool{}
	var out []int64
	for _, ps := range b.rows {
		for _, p := range ps {
			if p.From > from && p.From < to && !seen[p.From] {
				seen[p.From] = true
				out = append(out, p.From)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (r rate) cost(t tokens) float64 {
	return (float64(t.Input)*r.Input + float64(t.CacheRead)*r.CacheRead + float64(t.CacheWrite)*r.CacheWrite + float64(t.Output)*r.Output) / 1e6
}

/* ---------- online price lists ---------- */

var feeds = []struct{ name, url string }{
	{"models.dev", "https://models.dev/api.json"},
	{"litellm", "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"},
}

// tiered is what a price list says about one model, by prompt size.
type tiered map[int64]rate

// parseFeed understands both formats and keeps the providers that agy uses.
func parseFeed(b []byte) (map[string]tiered, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, err
	}
	out := map[string]tiered{}
	put := func(id string, over int64, in, cr, cw, o *float64) {
		if in == nil || o == nil || *in < 0 || *o < 0 {
			return
		}
		r := rate{Input: *in, Output: *o, CacheRead: *in, CacheWrite: *in}
		if cr != nil {
			r.CacheRead = *cr
		}
		if cw != nil {
			r.CacheWrite = *cw
		}
		k := slug(id)
		if out[k] == nil {
			out[k] = tiered{}
		}
		if _, dup := out[k][over]; !dup || !strings.Contains(id, "preview") {
			out[k][over] = r
		}
	}
	type cost struct {
		Input      *float64 `json:"input"`
		Output     *float64 `json:"output"`
		CacheRead  *float64 `json:"cache_read"`
		CacheWrite *float64 `json:"cache_write"`
	}
	for _, provider := range []string{"google", "anthropic", "openai"} {
		var p struct {
			Models map[string]struct {
				Cost *struct {
					cost
					Tiers []struct {
						cost
						Tier struct {
							Type string `json:"type"`
							Size int64  `json:"size"`
						} `json:"tier"`
					} `json:"tiers"`
				} `json:"cost"`
			} `json:"models"`
		}
		if raw, ok := top[provider]; !ok || json.Unmarshal(raw, &p) != nil {
			continue
		}
		for id, m := range p.Models {
			if m.Cost == nil {
				continue
			}
			put(id, 0, m.Cost.Input, m.Cost.CacheRead, m.Cost.CacheWrite, m.Cost.Output)
			for _, t := range m.Cost.Tiers {
				if t.Tier.Type == "context" {
					put(id, t.Tier.Size, t.Input, t.CacheRead, t.CacheWrite, t.Output)
				}
			}
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	for id, raw := range top { // LiteLLM: one flat object, prices per token
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if p := m["litellm_provider"]; p != "gemini" && p != "anthropic" && p != "openai" {
			continue
		}
		id = id[strings.LastIndexByte(id, '/')+1:]
		get := func(k string) *float64 {
			if f, ok := m[k].(float64); ok {
				f = float64(int64(f*1e12+.5)) / 1e6 // per million, without floating point dust
				return &f
			}
			return nil
		}
		put(id, 0, get("input_cost_per_token"), get("cache_read_input_token_cost"), get("cache_creation_input_token_cost"), get("output_cost_per_token"))
		for _, n := range []int64{100, 200, 272} {
			x := fmt.Sprintf("_above_%dk_tokens", n)
			put(id, n*1000, get("input_cost_per_token"+x), get("cache_read_input_token_cost"+x), get("cache_creation_input_token_cost"+x), get("output_cost_per_token"+x))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("价格目录里没有可用的模型")
	}
	return out, nil
}

type feedState struct {
	Source string `json:"source"`
	At     int64  `json:"at"`
	Error  string `json:"error,omitempty"`
}

// refreshPrices downloads the first price list that answers and applies it.
func (s *Server) refreshPrices(ctx context.Context) (feedState, error) {
	s.feedMu.Lock()
	defer s.feedMu.Unlock()
	s.feedTry = s.now()
	list := feeds
	var custom string
	if err := setting(ctx, s.db, "price_feed", &custom); err != nil {
		return feedState{}, err
	}
	if custom != "" {
		list = append([]struct{ name, url string }{{custom, custom}}, list...)
	}
	var errs []error
	for _, f := range list {
		b, err := download(ctx, f.url)
		var m map[string]tiered
		if err == nil {
			m, err = parseFeed(b)
		}
		if err == nil {
			err = s.applyFeed(ctx, f.name, m)
		}
		if err == nil {
			st := feedState{Source: f.name, At: s.now().Unix()}
			return st, putSetting(ctx, s.db, "price_feed_state", st)
		}
		errs = append(errs, fmt.Errorf("%s: %w", f.name, err))
	}
	err := errors.Join(errs...)
	var st feedState
	setting(ctx, s.db, "price_feed_state", &st)
	st.Error = err.Error()
	putSetting(ctx, s.db, "price_feed_state", st)
	return st, err
}

func download(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<20))
}

// applyFeed stores a downloaded price list. A model without any price gets one for
// its whole history. A known price is replaced only when the list itself changed,
// from now on: lists disagree about announced price changes, so the first look at a
// list must not override a price taken from the provider.
func (s *Server) applyFeed(ctx context.Context, source string, list map[string]tiered) error {
	now := s.now().Unix()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		wanted := map[string]bool{}
		for _, p := range builtin {
			wanted[p.Model] = true
		}
		rows, err := tx.Query(`SELECT model FROM models`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var m string
			if err := rows.Scan(&m); err != nil {
				rows.Close()
				return err
			}
			for _, a := range append(aliases(m), aliases(s.mainModel(m))...) {
				wanted[a] = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for model, t := range list {
			cur, err := json.Marshal(t)
			if err != nil {
				return err
			}
			var prev string
			err = tx.QueryRow(`SELECT cost FROM feed WHERE source=? AND model=?`, source, model).Scan(&prev)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if wanted[model] {
				var known int
				if err := tx.QueryRow(`SELECT count(*) FROM prices WHERE model=? AND source<>'custom'`, model).Scan(&known); err != nil {
					return err
				}
				from := int64(-1)
				if known == 0 {
					from = 0
				} else if prev != "" && prev != string(cur) && !maps.Equal(s.known(model, now), t) {
					from = now
				}
				for over, r := range t {
					if from >= 0 {
						if err := putPrice(tx, price{model, "auto", from, over, r}); err != nil {
							return err
						}
					}
				}
			}
			if _, err := tx.Exec(`INSERT INTO feed VALUES(?,?,?) ON CONFLICT DO UPDATE SET cost=excluded.cost`, source, model, string(cur)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := s.prices.reload(s.db); err != nil {
		return err
	}
	return s.groupModels(ctx)
}

// known returns the current price by prompt size, leaving out custom ones.
func (s *Server) known(model string, t int64) tiered {
	s.prices.RLock()
	defer s.prices.RUnlock()
	var best price
	out := tiered{}
	for _, p := range s.prices.rows[model] {
		if p.Source == "custom" || p.From > t {
			continue
		}
		if len(out) == 0 || p.From > best.From || (p.From == best.From && rank[p.Source] > rank[best.Source]) {
			best, out = p, tiered{}
		}
		if p.From == best.From && p.Source == best.Source {
			out[p.Over] = p.rate
		}
	}
	return out
}

// adoptPrices prices newly seen models from the stored lists, and asks for a fresh
// list when that is not enough.
func (s *Server) adoptPrices(ctx context.Context, models []string) error {
	missing, found := false, false
	for _, m := range models {
		m = s.mainModel(m)
		if _, ok := s.prices.at(m, s.now().Unix(), 0); ok {
			continue
		}
		hit := false
		for _, a := range aliases(m) {
			var text string
			err := s.db.QueryRowContext(ctx, `SELECT cost FROM feed WHERE model=? ORDER BY source DESC LIMIT 1`, a).Scan(&text)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			var t tiered
			if err == nil {
				err = json.Unmarshal([]byte(text), &t)
			}
			if err != nil {
				return err
			}
			if err := s.tx(ctx, func(tx *sql.Tx) error {
				for over, r := range t {
					if err := putPrice(tx, price{a, "auto", 0, over, r}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			hit, found = true, true
			break
		}
		missing = missing || !hit
	}
	if found {
		if err := s.prices.reload(s.db); err != nil {
			return err
		}
	}
	if missing {
		select {
		case s.wakeCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// refreshLoop updates prices once a day, and soon after an unknown model shows up.
func (s *Server) refreshLoop(ctx context.Context) {
	var st feedState
	setting(ctx, s.db, "price_feed_state", &st)
	timer := time.NewTimer(max(5*time.Second, time.Until(time.Unix(st.At, 0).Add(24*time.Hour))))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wakeCh:
			s.feedMu.Lock()
			recent := s.now().Sub(s.feedTry) < time.Hour
			s.feedMu.Unlock()
			if recent {
				continue
			}
		}
		next := 24 * time.Hour
		if st, err := s.refreshPrices(ctx); err != nil {
			s.log.Printf("更新模型价格失败，继续使用现有价格：%v", err)
			next = time.Hour
		} else {
			s.log.Printf("模型价格已更新，来源 %s", st.Source)
		}
		timer.Reset(next)
	}
}
