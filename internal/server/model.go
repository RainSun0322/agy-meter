package server

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	dateSuffix   = regexp.MustCompile(`-20\d{6}$`)
	effortSuffix = regexp.MustCompile(`-(none|minimal|low|medium|high|xhigh|max|thinking|preview)$`)
	effortNote   = regexp.MustCompile(`(?i)\s*\((none|minimal|low|medium|high|xhigh|max|thinking|preview)\)\s*$`)
	testSuffix   = regexp.MustCompile(`-([a-z]|tiered)$`)
	version      = regexp.MustCompile(`(-\d+)+`)
	notWord      = regexp.MustCompile(`[^a-z0-9]+`)
	generation   = regexp.MustCompile(`-\d+`)
	placeholder  = regexp.MustCompile(`^(unknown|default|gemini-pro-default)?$`)
	vendor       = regexp.MustCompile(`^(gemini|orchestrator|claude|gpt)-`)
)

// slug brings the many spellings of a model to one form: gemini-4-neon-high,
// "Gemini 4 Neon (High)" and gemini-4-neon all become gemini-4-neon.
func slug(s string) string {
	s, _, _ = strings.Cut(strings.ToLower(s), "@")
	s = strings.Trim(notWord.ReplaceAllString(s, "-"), "-")
	s = dateSuffix.ReplaceAllString(s, "")
	for {
		t := effortSuffix.ReplaceAllString(s, "")
		if t == s {
			return s
		}
		s = t
	}
}

// canonical returns the key under which a model is counted, and its display name.
// Reasoning effort is dropped: it changes how many tokens are used, not their price.
// Internal ids such as MODEL_PLACEHOLDER_M26 say nothing; then the display name decides.
func canonical(id, label string) (key, name string) {
	key, name = slug(id), effortNote.ReplaceAllString(strings.TrimSpace(label), "")
	if s := slug(name); s != "" && (placeholder.MatchString(key) || (!vendor.MatchString(key) && vendor.MatchString(s))) {
		key = s
	}
	if key == "" {
		key = "unknown"
	}
	if name == "" {
		name = key
	}
	return key, name
}

// family is the quota group a model draws from, as in the bucket ids of agy.
func family(model string) string {
	if strings.HasPrefix(model, "gemini") || strings.HasPrefix(model, "orchestrator") {
		return "gemini"
	}
	return "3p"
}

// aliases lists the keys to try when looking up a price. agy says gemini-4-helium
// where the price lists say gemini-helium.
func aliases(model string) []string {
	out := []string{model}
	if i := generation.FindStringIndex(model); i != nil {
		out = append(out, model[:i[0]]+model[i[1]:])
	}
	return out
}

// pretty makes a key readable where agy gave no name: gemini-3-8-flash is Gemini 3.8 Flash.
func pretty(key string) string {
	if key == "unknown" {
		return "未知模型"
	}
	var out []string
	number := false
	for _, w := range strings.Split(key, "-") {
		digits := w != "" && strings.Trim(w, "0123456789") == ""
		switch {
		case w == "":
		case digits && number:
			out[len(out)-1] += "." + w
		case w == "gpt" || w == "tts":
			out = append(out, strings.ToUpper(w))
		default:
			out = append(out, strings.ToUpper(w[:1])+w[1:])
		}
		number = digits
	}
	return strings.Join(out, " ")
}

// label is what agy calls a model, or nothing if that says no more than the id.
func label(id, name string) string {
	if name == id || name == pretty(id) {
		return ""
	}
	return name
}

// newest finds the model that a name without a version stands for: agy used to call Gemini 4
// Neon just Gemini Neon.
func newest(name string, known []string) string {
	best, top := "", []int(nil)
	for _, k := range known {
		at := version.FindStringIndex(k)
		if at == nil || k[:at[0]]+k[at[1]:] != name {
			continue
		}
		var v []int
		for _, n := range strings.Split(k[at[0]+1:at[1]], "-") {
			x, _ := strconv.Atoi(n)
			v = append(v, x)
		}
		if best == "" || slices.Compare(v, top) > 0 {
			best, top = k, v
		}
	}
	return best
}

// settle finds the model that an id belongs to. One model comes with several ids: variants
// under test (gemini-4-neon-c), service tiers (gemini-3-8-flash-tiered) and old names
// (gemini-neon). Whatever has a price of its own is a model of its own. seen lists the ids on
// record.
func (s *Server) settle(ctx context.Context, key, name string, seen []string) string {
	if key == "unknown" {
		return key
	}
	priced := s.prices.models()
	known := append(slices.Clone(seen), priced...)
	if version.FindStringIndex(key) == nil {
		if n := newest(key, known); n != "" {
			return n
		}
	}
	has := func(k string) bool {
		for _, a := range aliases(k) {
			var n int
			if slices.Contains(priced, a) || s.db.QueryRowContext(ctx, `SELECT count(*) FROM feed WHERE model=?`, a).Scan(&n) == nil && n > 0 {
				return true
			}
		}
		return false
	}
	if has(key) {
		return key
	}
	for _, k := range []string{slug(name), testSuffix.ReplaceAllString(key, "")} {
		if k == key || !vendor.MatchString(k) {
			continue
		}
		if version.FindStringIndex(k) == nil {
			if n := newest(k, known); n != "" {
				return n
			}
		}
		if has(k) {
			return k
		}
	}
	return key
}

// mainModel returns the model that an id is counted as.
func (s *Server) mainModel(id string) string {
	if m, ok := s.mains.Load(id); ok {
		return m.(string)
	}
	return id
}

// groupModels decides for new ids which model they belong to. Usage keeps the id it was
// recorded under. A decision is final: when Gemini 5 Neon appears, the old usage of Gemini
// Neon stays with Gemini 4 Neon.
func (s *Server) groupModels(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT m.model,m.name,coalesce(g.main,'') FROM models m LEFT JOIN model_main g ON g.model=m.model ORDER BY m.model`)
	if err != nil {
		return err
	}
	defer rows.Close()
	names := map[string]string{}
	var seen []string
	for rows.Next() {
		var id, name, main string
		if err := rows.Scan(&id, &name, &main); err != nil {
			return err
		}
		seen = append(seen, id)
		if main != "" {
			s.mains.Store(id, main)
		} else {
			names[id] = name
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range seen {
		name, open := names[id]
		if !open {
			continue
		}
		main := s.settle(ctx, id, name, seen)
		if main = s.mainModel(main); main == id {
			continue
		}
		if err := s.tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT OR IGNORE INTO model_main VALUES(?,?)`, id, main)
			return err
		}); err != nil {
			return err
		}
		s.mains.Store(id, main)
		s.log.Printf("模型 %s 归入 %s 统计", id, main)
	}
	return s.assignColours(ctx)
}
