package server

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// parts writes a column as "name=tokens/$cost", tokens in millions, in the order of the series.
func (u usagePage) parts(c *column) string {
	var out []string
	for _, s := range u.Series {
		if n, ok := c.Tokens[s.Key]; ok {
			name, _, _ := strings.Cut(s.Name, "***")
			out = append(out, fmt.Sprintf("%s=%d/$%g", name, n/1e6, c.Cost[s.Key]))
		} else if _, ok := c.Cost[s.Key]; ok {
			out = append(out, "a cost without tokens")
		}
	}
	if len(c.Tokens) != len(c.Cost) || len(out) != len(c.Tokens) {
		out = append(out, "parts without a name")
	}
	return strings.Join(out, " ")
}

func (u usagePage) days(days []timeRow) string {
	var out []string
	for _, d := range days {
		if s := u.parts(&d.column); s != "" {
			out = append(out, d.Day[8:]+": "+s)
		}
	}
	return strings.Join(out, ", ")
}

// Days and rows are columns that can be divided by any dimension.
func TestDividedColumns(t *testing.T) {
	w := newWorld(t) // 20:00 on the 23rd in Shanghai
	pc, vps := w.device(0, "pc"), w.device(0, "vps")
	n := 0
	call := func(account, app, model string, days int, millions int64) api.Call {
		n++
		c := w.call(n, account, model, millions*1e6, 0)
		c.App, c.TS = app, c.TS-int64(days)*86400
		return c
	}
	// Prices per million input tokens: Neon $3, Opus $4. Opus counts half.
	const neon, opus, odd = "gemini-4-neon", "claude-opus-5-5", "gemini-7-xenon"
	both := []api.Account{acct("main", true), acct("spare", false)}
	pc.send(api.Report{Accounts: both, Usage: []api.Call{
		call("main", "cli", neon, 0, 1), call("main", "t3", neon, 1, 2), call("main", "t3", opus, 1, 1), call("spare", "cli", neon, 3, 4)}})
	vps.send(api.Report{Accounts: both[1:], Usage: []api.Call{call("spare", "t3", opus, 0, 8), call("spare", "t3", odd, 0, 5)}})
	w.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"claude-opus-5-5":0.5}}`, nil)

	for _, x := range []struct{ query, rows, days string }{
		{"by=model&stack=account", "Gemini 4 Neon: s=4/$12 m=3/$9 | Claude Opus 5.5: s=8/$16 m=1/$2 | Gemini 7 Xenon: s=5/$0",
			"20: s=4/$12, 22: m=3/$8, 23: s=13/$16 m=1/$3"},
		{"by=model&stack=device", "Gemini 4 Neon: pc=7/$21 | Claude Opus 5.5: pc=1/$2 vps=8/$16 | Gemini 7 Xenon: vps=5/$0",
			"20: pc=4/$12, 22: pc=3/$8, 23: pc=1/$3 vps=13/$16"},
		{"by=model&stack=user", "Gemini 4 Neon: boss=7/$21 | Claude Opus 5.5: boss=9/$18 | Gemini 7 Xenon: boss=5/$0", "20: boss=4/$12, 22: boss=3/$8, 23: boss=14/$19"},
		{"by=account", "s: Gemini 4 Neon=4/$12 Claude Opus 5.5=8/$16 Gemini 7 Xenon=5/$0 | m: Gemini 4 Neon=3/$9 Claude Opus 5.5=1/$2",
			"20: Gemini 4 Neon=4/$12, 22: Gemini 4 Neon=2/$6 Claude Opus 5.5=1/$2, 23: Gemini 4 Neon=1/$3 Claude Opus 5.5=8/$16 Gemini 7 Xenon=5/$0"},
		{"by=account&stack=app", "s: T3 Code=13/$16 终端=4/$12 | m: T3 Code=3/$8 终端=1/$3", "20: 终端=4/$12, 22: T3 Code=3/$8, 23: T3 Code=13/$16 终端=1/$3"},
		{"by=device&stack=account&model=" + neon, "pc: s=4/$12 m=3/$9", "20: s=4/$12, 22: m=2/$6, 23: m=1/$3"},
		// The rows are those of today, while the days start earlier.
		{"by=model&stack=account&days=2", "Claude Opus 5.5: s=8/$16 m=1/$2 | Gemini 4 Neon: m=3/$9 | Gemini 7 Xenon: s=5/$0", "20: s=4/$12, 22: m=3/$8, 23: s=13/$16 m=1/$3"},
		{"by=model&stack=account&days=1", "Claude Opus 5.5: s=8/$16 | Gemini 4 Neon: m=1/$3 | Gemini 7 Xenon: s=5/$0", "23: s=13/$16 m=1/$3"},
	} {
		u := w.page(w.admn, x.query)
		var rows []string
		tokens, calls, cost, daily := int64(0), int64(0), 0., int64(0)
		for _, r := range u.Rows {
			name, _, _ := strings.Cut(r.Name, "***")
			rows = append(rows, name+": "+u.parts(r.Column))
			for k, n := range r.Column.Tokens {
				tokens, calls, cost = tokens+n, calls+r.Column.Calls[k], cost+r.Column.Cost[k]
			}
			if !near(r.Column.USD, r.USD) {
				t.Errorf("%s: %s costs $%g and $%g", x.query, r.Name, r.Column.USD, r.USD)
			}
		}
		if got := strings.Join(rows, " | "); got != x.rows {
			t.Errorf("%s:\n got %s\nwant %s", x.query, got, x.rows)
		}
		if got := u.days(u.Daily); got != x.days {
			t.Errorf("%s:\n got %s\nwant %s", x.query, got, x.days)
		}
		for _, d := range u.Daily {
			for _, n := range d.Calls {
				daily += n
			}
		}
		if calls != u.Total.Calls || daily < calls || !strings.Contains(x.query, "days") && daily != calls {
			t.Errorf("%s: %d calls in the rows and %d in the days, not %d", x.query, calls, daily, u.Total.Calls)
		}
		if tokens != u.Total.Total() || !near(cost, u.Total.Weighted) {
			t.Errorf("%s: the columns add up to %d and $%g, not to %d and $%g", x.query, tokens, cost, u.Total.Total(), u.Total.Weighted)
		}
	}

	// The chart of a row is divided like the others.
	u := w.page(w.admn, "by=model&stack=account&open="+opus+"&open="+neon)
	if a, b := u.days(deref(u.row(t, "Gemini 4 Neon").Daily)), u.days(deref(u.row(t, "Claude Opus 5.5").Daily)); a != "20: s=4/$12, 22: m=2/$6, 23: m=1/$3" || b != "22: m=1/$2, 23: s=8/$16" {
		t.Error(a, "|", b)
	}

	// What may not be named is not a part of a column either.
	eve, _ := w.sub("eve", ","+see("all=u"))
	bob, _ := w.sub("bob", ","+see("own=uqad all=u"))
	for _, stack := range []string{"account", "device", "pool", "group", "nonsense"} {
		if code, _ := eve.do("GET", "/api/usage?stack="+stack, ""); code != 403 {
			t.Errorf("%s: %d", stack, code)
		}
	}
	// The server can choose it: accounts for models, if there are several, and else models.
	for query, want := range map[string]string{"": "account", "&account=1": "model", "&device=1": "account", "&device=2": "model", "&model=" + opus: "account", "&by=account": "model", "&by=app": "model"} {
		if u := w.page(w.admn, "stack=auto"+query); u.Stack != want {
			t.Errorf("%q is divided by %s, not %s", query, u.Stack, want)
		}
	}
	if u := w.page(eve, "stack=auto"); u.Stack != "model" {
		t.Error("eve may not know accounts:", u.Stack)
	}
	if u := w.page(bob, "stack=account"); u.days(u.Daily) != "20: boss=4/$12, 22: boss=3/$8, 23: boss=14/$19" || len(u.Series) != 1 {
		t.Errorf("%s %+v", u.days(u.Daily), u.Series)
	}
}

// A range can begin and end with any hour. Below 36 hours there is a bar for each of them.
func TestRangesInHours(t *testing.T) {
	w := newWorld(t) // 20:00 on the 23rd in Shanghai
	d := w.device(0, "pc")
	var calls []api.Call
	add := func(from time.Time, hours int) { // one call in each hour
		for i := range hours {
			c := w.call(len(calls)+1, "", "gemini-4-neon", 1, 0)
			c.TS = from.Add(time.Duration(i)*time.Hour + 17*time.Minute).Unix()
			calls = append(calls, c)
		}
	}
	add(time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC), 68) // from the 21st, 0:00 to the 23rd, 19:59
	add(time.Date(2026, 10, 24, 22, 0, 0, 0, time.UTC), 25) // the 25th in Berlin, when 2:00 comes twice
	add(time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC), 23)  // the 29th there, when it does not come at all
	d.send(api.Report{Usage: calls})
	for _, x := range []struct{ zone, from, to, want string }{
		{"Asia/Shanghai", "2026-12-22T08", "2026-12-22T11", "3 in 3 hours from 22 08:00 to 22 10:00, 12-22:8 to 12-22:11"},
		{"Asia/Shanghai", "2026-12-22T8", "2026-12-22T9", "1 in 1 hours from 22 08:00 to 22 08:00, 12-22:8 to 12-22:9"},
		{"Asia/Shanghai", "2026-12-21T20", "2026-12-22T07", "11 in 11 hours from 21 20:00 to 22 06:00, 12-21:20 to 12-22:7"},
		{"Asia/Shanghai", "2026-12-21T12", "2026-12-22T23", "35 in 35 hours from 21 12:00 to 22 22:00, 12-21:12 to 12-22:23"},
		{"Asia/Shanghai", "2026-12-21T12", "2026-12-22T24", "36 in 2 days from 21  to 22 , 12-21:12 to 12-22:24"}, // that is 36 hours
		{"Asia/Shanghai", "2026-12-21T23", "2026-12-23T01", "26 in 26 hours from 21 23:00 to 23 00:00, 12-21:23 to 12-23:1"},
		{"Asia/Shanghai", "2026-12-23T18", "2026-12-23T24", "2 in 6 hours from 23 18:00 to 23 23:00, 12-23:18 to 12-23:24"},
		{"Asia/Shanghai", "2026-12-22", "2026-12-22", "24 in 24 hours from 22 00:00 to 22 23:00, 12-22:0 to 12-22:24"}, // like pages of older versions
		{"Asia/Shanghai", "2026-12-22", "2026-12-23", "44 in 2 days from 22  to 23 , 12-22:0 to 12-23:24"},
		{"Europe/Berlin", "2026-10-25T02", "2026-10-25T03", "2 in 2 hours from 25 02:00 to 25 02:00, 10-25:2 to 10-25:3"},
		{"Europe/Berlin", "2026-10-25T01", "2026-10-25T04", "4 in 4 hours from 25 01:00 to 25 03:00, 10-25:1 to 10-25:4"},
		{"Europe/Berlin", "2026-03-29T01", "2026-03-29T04", "2 in 2 hours from 29 01:00 to 29 03:00, 03-29:1 to 03-29:4"},
		{"Europe/Berlin", "2026-03-29T02", "2026-03-29T04", "1 in 1 hours from 29 03:00 to 29 03:00, 03-29:3 to 03-29:4"},
	} {
		w.admn.ok("PUT", "/api/admin/settings", `{"timezone":"`+x.zone+`"}`, nil)
		u := w.cycle(w.admn, "from="+x.from+"&to="+x.to)
		first, last, drawn := u.Daily[0], u.Daily[len(u.Daily)-1], int64(0)
		for _, r := range u.Daily {
			drawn += r.Tokens["gemini-4-neon"]
			if r.Tokens["gemini-4-neon"] != 1 && u.Bar == "hour" && r.Day+r.Hour < "2026-12-2320" { // that is now
				t.Errorf("%s to %s: %+v", x.from, x.to, r)
			}
		}
		got := fmt.Sprintf("%d in %d %ss from %s %s to %s %s, %s:%d to %s:%d", u.Total.Input, len(u.Daily), u.Bar, first.Day[8:], first.Hour, last.Day[8:], last.Hour, u.From[5:], u.Hours[0], u.To[5:], u.Hours[1])
		if got != x.want || drawn != u.Total.Input {
			t.Errorf("%s to %s, %s: %s\nwant %s, %d are drawn", x.from, x.to, x.zone, got, x.want, drawn)
		}
	}
	for _, q := range []string{"from=2026-12-22T08&to=2026-12-22T08", "from=2026-12-22T09&to=2026-12-22T08", "from=2026-12-22T08&to=2026-12-22T25", "from=2026-12-22T-1&to=2026-12-22", "from=2026-12-22Tx&to=2026-12-22", "from=2026-12-22T&to=2026-12-22", "from=2026-12-22", "from=2010-01-01&to=2026-12-22"} {
		if code, _ := w.admn.do("GET", "/api/usage?"+q, ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
}

// Whatever costs the most comes first, and the factor of a model is part of its cost.
func TestWeightedCost(t *testing.T) {
	w := newWorld(t)
	d := w.device(0, "pc")
	d.send(api.Report{Accounts: []api.Account{acct("main", true), acct("spare", false)}, Usage: []api.Call{
		w.call(1, "main", "gemini-4-neon", 1e6, 0), w.call(2, "main", "gemini-4-neon-c", 1e6, 0), w.call(3, "spare", "claude-opus-5-5", 2e6, 0), w.call(4, "spare", "gemini-7-xenon", 9e6, 0)}})
	look := func(by string) string {
		u, out := w.page(w.admn, "by="+by), []string{}
		sum := 0.
		for _, r := range u.Rows {
			s := fmt.Sprintf("%s $%g $%g", r.Name, r.USD, r.Weighted)
			if r.Factor != nil {
				s += fmt.Sprintf(" %gx", *r.Factor)
			}
			parts := 0.
			for _, p := range r.Parts {
				parts += p.Weighted
			}
			if len(r.Parts) > 0 && !near(parts, r.Weighted) {
				t.Errorf("the parts of %s cost $%g", r.Name, parts)
			}
			out, sum = append(out, s), sum+r.Weighted
		}
		if !near(sum, u.Total.Weighted) {
			t.Errorf("by %s: $%g in all, but the rows cost $%g", by, u.Total.Weighted, sum)
		}
		return strings.Join(out, ", ")
	}
	if got := look("model"); got != "Claude Opus 5.5 $8 $8 1x, Gemini 4 Neon $6 $6 1x, Gemini 7 Xenon $0 $0 1x" {
		t.Error(got)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"claude-opus-5-5":0.25,"gemini-4-neon":3,"gemini-7-xenon":5}}`, nil)
	if got := look("model"); got != "Gemini 4 Neon $6 $18 3x, Claude Opus 5.5 $8 $2 0.25x, Gemini 7 Xenon $0 $0 5x" {
		t.Error(got)
	}
	if got := look("account"); got != "m***n@gmail.com $6 $18, s***e@gmail.com $8 $2" {
		t.Error(got)
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"quota_factor":{"claude-opus-5-5":0}}`, nil)
	if got := look("model"); got != "Gemini 4 Neon $6 $18 3x, Gemini 7 Xenon $0 $0 5x, Claude Opus 5.5 $8 $0 0x" {
		t.Error(got)
	}
	// The parts of the columns have their factors, too, if they are models.
	for query, want := range map[string]string{"by=account": "Gemini 4 Neon 3x Gemini 7 Xenon 5x Claude Opus 5.5 0x ", "stack=account": "m***n@gmail.com s***e@gmail.com ", "by=account&stack=user": "boss "} {
		got := ""
		for _, s := range w.page(w.admn, query).Series {
			if got += s.Name + " "; s.Factor != nil {
				got += fmt.Sprintf("%gx ", *s.Factor)
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
	eve, _ := w.sub("eve", ","+see("all=u"))
	if u := w.page(eve, ""); !near(u.Total.USD, 14) || !near(u.Total.Weighted, 18) || !slices.Equal(u.Unpriced, []string{"Gemini 7 Xenon"}) {
		t.Errorf("%+v", u.Total)
	}
}

// A single day is shown by the hour, whatever its hours are like.
func TestHoursOfADay(t *testing.T) {
	type u struct{ Daily []timeRow }
	for _, x := range []struct {
		zone, day string
		bars      int
		odd       string // hours that are not twelve slots long
	}{
		{"Asia/Shanghai", "2026-12-22", 24, ""},
		{"Asia/Kathmandu", "2026-12-22", 24, ""},             // a quarter to the hour of UTC
		{"Europe/Berlin", "2026-10-25", 25, ""},              // 02:00 comes twice
		{"Europe/Berlin", "2026-03-29", 23, ""},              // and not at all
		{"Australia/Lord_Howe", "2026-04-05", 25, "01:00=6"}, // clocks change by half an hour
		{"Australia/Lord_Howe", "2026-10-04", 24, "02:00=6"},
	} {
		w := newWorld(t)
		w.admn.ok("PUT", "/api/admin/settings", `{"timezone":"`+x.zone+`"}`, nil)
		d := w.device(0, "pc")
		loc, _ := time.LoadLocation(x.zone)
		day, _ := time.ParseInLocation(time.DateOnly, x.day, loc)
		var calls []api.Call
		hours := map[string]int64{}
		for at := day; at.Before(day.AddDate(0, 0, 1)); at = at.Add(5 * time.Minute) {
			c := w.call(len(calls)+1, "main", "gemini-4-neon", 1, 0)
			c.TS = at.Unix()
			calls = append(calls, c)
			hours[at.Format("15:00")]++
		}
		edge := w.call(1000, "main", "gemini-4-neon", 1000, 0) // these belong to the days next to it
		edge.TS = day.Unix() - 1
		after := edge
		after.ID, after.TS = id(1001), day.AddDate(0, 0, 1).Unix()
		d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: append(calls, edge, after)})
		var page u
		w.admn.ok("GET", "/api/usage?from="+x.day+"&to="+x.day, "", &page)
		got, odd := map[string]int64{}, ""
		for i, r := range page.Daily {
			n := r.Tokens["gemini-4-neon"]
			got[r.Hour] += n
			if n != 12 {
				odd += fmt.Sprintf("%s=%d", r.Hour, n)
			}
			if r.Day != x.day || r.Later || i > 0 && r.Hour < page.Daily[i-1].Hour {
				t.Errorf("%s %s: %+v", x.zone, x.day, r)
			}
		}
		if len(page.Daily) != x.bars || odd != x.odd || !maps.Equal(got, hours) {
			t.Errorf("%s %s: %d bars, %q, %v, want %v", x.zone, x.day, len(page.Daily), odd, got, hours)
		}
	}

	// Today is complete, too, but the hours to come are marked.
	w := newWorld(t) // 20:00 in Shanghai
	d := w.device(0, "pc")
	d.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: []api.Call{w.call(1, "main", "gemini-4-neon", 7, 0)}})
	var page u
	w.admn.ok("GET", "/api/usage?days=1", "", &page)
	s := ""
	for _, r := range page.Daily {
		s += map[bool]string{true: "?", false: fmt.Sprint(r.Tokens["gemini-4-neon"])}[r.Later]
	}
	if s != strings.Repeat("0", 19)+"70???" || page.Daily[19].Hour != "19:00" {
		t.Error(s)
	}
}

// Where the clocks go forward at midnight, a day begins at one.
func TestDaysWithoutMidnight(t *testing.T) {
	for _, x := range []struct {
		zone, day string
		hours     int
	}{
		{"America/Santiago", "2026-09-06", 23}, {"America/Havana", "2026-03-08", 23}, {"Asia/Beirut", "2026-03-29", 23}, {"Africa/Cairo", "2026-04-24", 23},
		{"America/Santiago", "2026-04-05", 24}, {"Atlantic/Azores", "2026-10-25", 25}, // the hour before midnight comes twice, or the one after it
		{"Europe/Berlin", "2026-10-25", 25}, {"Asia/Shanghai", "2026-09-06", 24},
	} {
		w := newWorld(t)
		w.admn.ok("PUT", "/api/admin/settings", `{"timezone":"`+x.zone+`"}`, nil)
		loc, _ := time.LoadLocation(x.zone)
		noon, _ := time.ParseInLocation(time.DateTime, x.day+" 12:00:00", loc)
		date := func(days int) string { return noon.AddDate(0, 0, days).Format(time.DateOnly) }
		pc := w.device(0, "pc")
		for _, last := range []int{0, 2} { // that day until almost midnight, and two days later
			now := noon.AddDate(0, 0, last)
			if last == 0 {
				now = noon.Add(11*time.Hour + 30*time.Minute)
			}
			w.now = now
			var calls []api.Call
			for at := noon.AddDate(0, 0, -3); at.Before(now); at = at.Add(20 * time.Minute) {
				c := w.call(len(calls)+1, "main", "gemini-4-neon", 1e6, 0)
				c.TS = at.Unix()
				calls = append(calls, c)
			}
			// check looks at the days from one to another, and at what was used in them since some time.
			check := func(query string, from, to int, since time.Time) {
				t.Helper()
				want, got := map[string]int64{}, map[string]int64{}
				for _, c := range calls {
					if at := time.Unix(c.TS, 0).In(loc); !at.Before(since) && at.Format(time.DateOnly) >= date(from) && at.Format(time.DateOnly) <= date(to) {
						want[at.Format(time.DateOnly)]++
					}
				}
				u, days := w.cycle(w.admn, query), map[string]bool{}
				for _, d := range u.Daily {
					days[d.Day] = true
					if n := d.Tokens["gemini-4-neon"]; n > 0 {
						got[d.Day] += n / 1e6
					}
				}
				if !maps.Equal(got, want) || len(days) != to-from+1 || u.From != date(from) || u.To != date(to) {
					t.Errorf("%s at %s, %s: %s to %s, %d days with %v, want %v", x.zone, now.Format("01-02 15:04"), query, u.From, u.To, len(days), got, want)
				}
				if from == to && len(u.Daily) != x.hours {
					t.Errorf("%s at %s, %s: %d hours, want %d", x.zone, now.Format("01-02 15:04"), query, len(u.Daily), x.hours)
				}
			}
			for i, day := range []int{-2, 0} { // when the week began
				began := noon.AddDate(0, 0, day).Add(-3 * time.Hour)
				pc.send(api.Report{Accounts: []api.Account{acct("main", true)}, Usage: calls, Quota: []api.Reading{
					{Acct: key("main"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: began.Add(week * time.Second).Unix(), At: now.Unix() - 1 + int64(i)}}})
				check("cycle=weekly", day, last, began)
			}
			check("from="+date(0)+"&to="+date(last), 0, last, time.Time{})
			check("from="+date(-1)+"&to="+date(0), -1, 0, time.Time{})
			check("from="+date(-2)+"&to="+date(-1), -2, -1, time.Time{})
			check(fmt.Sprintf("days=%d", last+7), -6, last, time.Time{})
		}
	}
}
