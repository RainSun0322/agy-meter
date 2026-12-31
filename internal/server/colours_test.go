package server

import (
	"fmt"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// A model keeps its colour, whatever else is used or shown, until an administrator chooses another one.
func TestColours(t *testing.T) {
	w := newWorld(t)
	bob, id := w.sub("bob", "")
	d, n := w.device(id, "pc"), 0
	use := func(days int, models ...string) {
		t.Helper()
		var rep api.Report
		for _, m := range models {
			n++
			c := w.call(n, "", m, 1000, 1)
			c.TS -= int64(days) * 86400
			rep.Usage = append(rep.Usage, c)
		}
		if code, _ := d.send(rep); code != 200 {
			t.Fatal(code)
		}
	}
	check := func(b *browser, query string, want map[string]string) {
		t.Helper()
		var u struct{ Series []layer }
		b.ok("GET", "/api/usage?by=device&stack=model&"+query, "", &u)
		got := map[string]string{}
		for _, x := range u.Series {
			if got[x.Key] = fmt.Sprint(x.Slot); x.Colour != "" {
				got[x.Key] += " " + x.Colour
			}
		}
		if len(want) != len(got) {
			t.Errorf("%s: %v, want %v", query, got, want)
		}
		for k, x := range want {
			if got[k] != x {
				t.Errorf("%s: %s has %q, want %q", query, k, got[k], x)
			}
		}
	}
	use(20, "gemini-3-1-pro", "gemini-4-neon", "claude-opus-5-5")
	use(0, "gemini-4-neon", "gemini-4-neon-c", "gemini-3-8-flash", "unknown")
	check(w.admn, "days=1", map[string]string{"gemini-4-neon": "2", "gemini-3-8-flash": "10", "unknown": "0"})
	all := map[string]string{"gemini-4-neon": "2", "gemini-3-8-flash": "10", "unknown": "0", "gemini-3-1-pro": "12", "claude-opus-5-5": "4"}
	check(w.admn, "days=30", all)
	check(bob, "days=30", all)

	// Those that come later take what is left, and in the end that of the one which was used last the
	// longest ago.
	use(5, "gpt-oss-120b", "gemini-3-6-flash", "gemini-3-flash")
	use(1, "gemini-3-1-flash-lite", "gemini-3-5-flash-lite", "claude-opus-4-8", "gemini-4-carbon", "claude-sonnet-4-8")
	use(0, "gemini-4-carbon", "gemini-3-1-pro")
	use(0, "claude-haiku-9", "gemini-4-helium")
	for k, x := range map[string]string{"gpt-oss-120b": "11", "gemini-3-6-flash": "7", "gemini-3-flash": "9", "gemini-3-1-flash-lite": "8", "gemini-3-5-flash-lite": "1", "gemini-4-carbon": "3", "claude-opus-4-8": "5", "claude-sonnet-4-8": "6",
		"gemini-4-helium": "4", "claude-haiku-9": "7"} {
		all[k] = x
	}
	check(w.admn, "days=30", all)

	put := func(b *browser, body string, want int) {
		t.Helper()
		if code, text := b.do("PUT", "/api/admin/settings", body); code != want {
			t.Errorf("%s: %d %s", body, code, text)
		}
	}
	put(w.admn, `{"model_colours":{"gemini-4-neon":"#ABCDEF","claude-opus-5-5":"#d97757"}}`, 200)
	put(w.admn, `{"model_colours":{"claude-opus-5-5":""}}`, 200)
	put(bob, `{"model_colours":{"gemini-4-neon":"#000000"}}`, 403)
	for _, x := range []string{"red", "#fff", "#12345g", "url(x)", "#123456;"} {
		put(w.admn, `{"model_colours":{"gemini-4-neon":"`+x+`"}}`, 400)
	}
	all["gemini-4-neon"] = "2 #abcdef"
	check(bob, "days=30", all)
	var ps []priceView
	w.admn.ok("GET", "/api/admin/prices", "", &ps)
	for _, p := range ps {
		if p.Used && (p.Slot == 0 || (p.Colour != "") != (p.Model == "gemini-4-neon")) || !p.Used && p.Slot != 0 {
			t.Errorf("%+v", p)
		}
	}
	w.now = w.now.Add(20 * 24 * time.Hour)
	if err := w.s.groupModels(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(w.admn, "days=60", all)
}
