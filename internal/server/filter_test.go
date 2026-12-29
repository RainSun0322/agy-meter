package server

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"agy-meter/internal/api"
)

type usagePage struct {
	Total    sum
	Rows     []usageRow
	Daily    []timeRow
	Series   []layer
	Stack    string
	Unpriced []string
	Choices  map[string][]option
}

func (w *world) page(b *browser, query string) (u usagePage) {
	w.t.Helper()
	b.ok("GET", "/api/usage?"+query, "", &u)
	return
}

func (u usagePage) row(t *testing.T, name string) usageRow {
	t.Helper()
	i := slices.IndexFunc(u.Rows, func(r usageRow) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("no row %s in %+v", name, u.Rows)
	}
	return u.Rows[i]
}

func (u usagePage) choice(dim string) string {
	var out []string
	for _, o := range u.Choices[dim] {
		out = append(out, o.Name+map[bool]string{true: "(-)"}[o.Empty])
	}
	return strings.Join(out, " ")
}

// chart sums up the days of a chart by model, as "days: day/model=tokens".
func chart(days []timeRow) string {
	out := fmt.Sprint(len(days), ":")
	for _, d := range days {
		for _, m := range []string{"gemini-4-neon", "claude-opus-5-5"} {
			if n := d.Tokens[m]; n != 0 {
				out += fmt.Sprintf(" %s/%s=%d", d.Day[8:], m[:3], n)
			}
		}
	}
	return out
}

func TestUsageFilters(t *testing.T) {
	w := newWorld(t) // 20:00 on the 23rd in Shanghai
	pc, vps := w.device(0, "pc"), w.device(0, "vps")
	n := 0
	call := func(account, app, model string, days int, in int64) api.Call {
		n++
		c := w.call(n, account, model, in, 0)
		c.App, c.TS = app, c.TS-int64(days)*86400
		return c
	}
	const neon, opus = "gemini-4-neon", "claude-opus-5-5"
	both := []api.Account{acct("main", true), acct("spare", false)}
	pc.send(api.Report{Accounts: both, Usage: []api.Call{
		call("main", "cli", neon, 0, 1), call("main", "t3", neon, 1, 20), call("main", "t3", opus, 1, 300), call("spare", "cli", neon, 3, 4000)}})
	vps.send(api.Report{Accounts: both[1:], Usage: []api.Call{call("spare", "t3", opus, 0, 50000), call("spare", "t3", neon, 20, 600000)}})
	main, spare := "m***n@gmail.com", "s***e@gmail.com"

	all := w.page(w.admn, "by=account")
	if all.Total.Input != 54321 || len(all.Rows) != 2 || all.Rows[0].Daily != nil {
		t.Errorf("%+v", all)
	}
	key := func(dim, name string) string {
		for _, o := range w.page(w.admn, "days=30").Choices[dim] {
			if o.Name == name {
				return o.Key
			}
		}
		t.Fatalf("%s is not offered", name)
		return ""
	}
	one, two := key("account", main), key("account", spare)
	if a, b, c := all.choice("account"), all.choice("device"), all.choice("app"); a != main+" "+spare || b != "pc vps" || c != "T3 Code 终端" {
		t.Error(a, b, c)
	}

	// Every number on the page follows the filters.
	for _, x := range []struct{ query, rows, chart, accounts, devices, apps, models string }{
		{"account=" + one, "Gemini 4 Neon=21 Claude Opus 5.5=300", "7: 22/gem=20 22/cla=300 23/gem=1", main + " " + spare, "pc vps(-)", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"},
		{"account=" + two, "Gemini 4 Neon=4000 Claude Opus 5.5=50000", "7: 20/gem=4000 23/cla=50000", main + " " + spare, "pc vps", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"},
		{"account=" + two + "&device=" + key("device", "pc"), "Gemini 4 Neon=4000", "7: 20/gem=4000", main + " " + spare, "pc vps", "T3 Code(-) 终端", "Claude Opus 5.5(-) Gemini 4 Neon"},
		{"account=" + one + "&account=" + two, "Gemini 4 Neon=4021 Claude Opus 5.5=50300", "7: 20/gem=4000 22/gem=20 22/cla=300 23/gem=1 23/cla=50000", main + " " + spare, "pc vps", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"},
		{"app=" + key("app", "T3 Code"), "Gemini 4 Neon=20 Claude Opus 5.5=50300", "7: 22/gem=20 22/cla=300 23/cla=50000", main + " " + spare, "pc vps", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"},
		{"model=" + opus, "Claude Opus 5.5=50300", "7: 22/cla=300 23/cla=50000", main + " " + spare, "pc vps", "T3 Code 终端(-)", "Claude Opus 5.5 Gemini 4 Neon"},
		{"pool=" + key("pool", spare), "Gemini 4 Neon=4000 Claude Opus 5.5=50000", "7: 20/gem=4000 23/cla=50000", main + "(-) " + spare, "pc vps", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"},
		{"account=" + two + "&days=1", "Claude Opus 5.5=50000", "24: 23/cla=50000", main + " " + spare, "pc(-) vps", "T3 Code 终端(-)", "Claude Opus 5.5 Gemini 4 Neon(-)"},   // hours
		{"account=" + two + "&days=2", "Claude Opus 5.5=50000", "7: 20/gem=4000 23/cla=50000", main + " " + spare, "pc vps", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"}, // the chart starts earlier
		{"account=" + two + "&days=30", "Gemini 4 Neon=604000 Claude Opus 5.5=50000", "30: 03/gem=600000 20/gem=4000 23/cla=50000", main + " " + spare, "pc vps", "T3 Code 终端", "Claude Opus 5.5 Gemini 4 Neon"},
		{"account=" + one + "&model=" + opus + "&days=1", "", "24:", main + "(-) " + spare, "pc(-) vps(-)", "T3 Code(-) 终端(-)", "Claude Opus 5.5(-) Gemini 4 Neon"},
		{"account=999", "", "7:", main + " " + spare, "pc(-) vps(-)", "T3 Code(-) 终端(-)", "Claude Opus 5.5(-) Gemini 4 Neon(-)"},
	} {
		u := w.page(w.admn, x.query)
		var rows []string
		var total int64
		for _, r := range u.Rows {
			rows = append(rows, fmt.Sprintf("%s=%d", r.Name, r.Input))
			total += r.Input
		}
		slices.Sort(rows)
		want := strings.Split(strings.ReplaceAll(x.rows, " Claude", "|Claude"), "|")
		slices.Sort(want)
		if strings.Join(rows, " ") != strings.Join(want, " ") || u.Total.Input != total {
			t.Errorf("%s: %v (%d), want %v", x.query, rows, u.Total.Input, want)
		}
		if got := chart(u.Daily); got != x.chart {
			t.Errorf("%s: chart %s, want %s", x.query, got, x.chart)
		}
		if got := []string{u.choice("account"), u.choice("device"), u.choice("app"), u.choice("model")}; !slices.Equal(got, []string{x.accounts, x.devices, x.apps, x.models}) {
			t.Errorf("%s: choices %q", x.query, got)
		}
		for _, d := range u.Daily {
			for m := range d.Tokens {
				if !slices.ContainsFunc(u.Series, func(s layer) bool { return s.Key == m && s.Name != "" }) {
					t.Errorf("%s: no name for %s", x.query, m)
				}
			}
		}
	}

	// An open row comes with the chart that the page would show for it.
	for _, days := range []string{"&days=1", "&days=7", "&days=30"} {
		for dim, names := range map[string][]string{"account": {main, spare}, "device": {"pc", "vps"}, "app": {"T3 Code", "终端"}, "model": {"Gemini 4 Neon", "Claude Opus 5.5"}, "pool": {main, spare}} {
			for _, name := range names {
				k := key(dim, name)
				u := w.page(w.admn, "by="+dim+"&open="+k+"&open=nothing"+days)
				for _, r := range u.Rows {
					if (r.Daily != nil) != (r.Key == k) {
						t.Errorf("%s %s%s: chart of %s: %v", dim, name, days, r.Name, r.Daily)
					}
				}
				i := slices.IndexFunc(u.Rows, func(r usageRow) bool { return r.Key == k })
				if i < 0 { // not used today
					continue
				}
				if alone := w.page(w.admn, dim+"="+k+days); !reflect.DeepEqual(alone.Daily, deref(u.Rows[i].Daily)) {
					t.Errorf("%s %s%s: %v, want %v", dim, name, days, chart(deref(u.Rows[i].Daily)), chart(alone.Daily))
				}
			}
		}
	}
	u := w.page(w.admn, "by=device&account="+two+"&open="+key("device", "pc")+"&open="+key("device", "vps"))
	if a, b := chart(deref(u.row(t, "pc").Daily)), chart(deref(u.row(t, "vps").Daily)); a != "7: 20/gem=4000" || b != "7: 23/cla=50000" {
		t.Error("open rows of a filtered page:", a, b)
	}

	// Usage that is summed up by user stays summed up.
	eve, _ := w.sub("eve", ","+see("all=u"))
	for _, q := range []string{"account=" + one, "device=" + key("device", "pc"), "pool=1"} {
		if code, _ := eve.do("GET", "/api/usage?"+q, ""); code != 403 {
			t.Errorf("%s: %d", q, code)
		}
	}
	bob, _ := w.sub("bob", ","+see("own=uqad all=u"))
	u = w.page(bob, "by=account")
	if len(u.Rows) != 1 || u.Rows[0].Name != "boss" || u.choice("account") != "boss" || u.choice("device") != "boss" {
		t.Errorf("%+v", u)
	}
	if u := w.page(bob, "by=account&account="+one+"&open="+one); u.Total.Calls != 0 || len(u.Rows) != 0 || chart(u.Daily) != "7:" {
		t.Errorf("a filter tells who used what: %+v", u)
	}
	if u := w.page(bob, "account="+u.Rows[0].Key); u.Total.Input != 54321 {
		t.Errorf("%+v", u.Total)
	}
}

// The panel counts on lists, even if they are empty.
func TestUsageWithoutAny(t *testing.T) {
	w := newWorld(t)
	for _, q := range []string{"", "by=account&open=1", "from=2027-01-01&to=2027-01-31", "cycle=5h", "cycle=weekly&by=account"} {
		_, text := w.admn.do("GET", "/api/usage?"+q, "")
		if strings.Contains(q, "cycle") && !strings.Contains(text, `"cycles":[]`) || strings.Contains(text, `"outside":null`) {
			t.Errorf("%s: %s", q, text)
		}
		for _, want := range []string{`"rows":[]`, `"daily":[`, `"series":[]`, `"models":{}`, `"choices":{"account":[],"app":[],"device":[],"model":[],"pool":[]}`} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %s in %s", q, want, text)
			}
		}
	}
}

func deref(days []*timeRow) (out []timeRow) {
	for _, d := range days {
		out = append(out, *d)
	}
	return
}
