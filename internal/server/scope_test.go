package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/api"
)

// see writes the rights of a sub-user as they are sent to the server. "own=uqad 3=u" allows
// usage, quota, accounts and devices on the own devices, and usage in group 3.
func see(text string) string {
	x := scopes{Groups: map[int64]rights{}}
	for _, f := range strings.Fields(text) {
		part, letters, _ := strings.Cut(f, "=")
		r := rights{strings.Contains(letters, "u"), strings.Contains(letters, "q"), strings.Contains(letters, "a"), strings.Contains(letters, "d")}
		switch part {
		case "own":
			x.Own = r
		case "family":
			x.Family = r
		case "group":
			x.Group = r
		case "all":
			x.All = r
		default:
			var id int64
			fmt.Sscan(part, &id)
			x.Groups[id] = r
		}
	}
	b, _ := json.Marshal(x)
	return `"scopes":` + string(b)
}

// spot is what one account did on one device, or "" for an account that is not known.
type spot struct {
	user, group, device, account, pool string
	tokens                             int64
}

// town has four users in three groups, some of whom share a quota with each other.
type town struct {
	*world
	users, groups map[string]int64
	bob           *browser
	spots         []spot
	pool          map[string]string // name of the pool, by account
}

func newTown(t *testing.T) *town {
	w := newWorld(t)
	x := &town{world: w, users: map[string]int64{"boss": 0}, groups: map[string]int64{}, pool: map[string]string{}}
	w.admn.ok("POST", "/api/admin/groups", `{"name":"studio"}`, nil)
	w.admn.ok("POST", "/api/admin/groups", `{"name":"lab"}`, nil)
	var me struct {
		User   choice
		Groups []group
	}
	w.admn.ok("GET", "/api/me", "", &me)
	x.groups = map[string]int64{"home": me.Groups[0].ID, "studio": me.Groups[1].ID, "lab": me.Groups[2].ID}
	x.bob, x.users["bob"] = w.sub("bob", fmt.Sprintf(`,"group":%d`, x.groups["studio"]))
	_, x.users["amy"] = w.sub("amy", fmt.Sprintf(`,"group":%d`, x.groups["studio"]))
	_, x.users["cat"] = w.sub("cat", fmt.Sprintf(`,"group":%d`, x.groups["lab"]))
	for i, s := range []spot{
		{"boss", "home", "bossbox", "a1", "ab", 0}, {"boss", "home", "bossbox", "a2", "", 0}, {"boss", "studio", "bossnas", "a1", "ab", 0},
		{"bob", "studio", "bobbox", "b1", "ab", 0}, {"bob", "studio", "bobbox", "b2", "be", 0}, {"bob", "lab", "bobvps", "b2", "be", 0}, {"bob", "lab", "bobvps", "b3", "", 0},
		{"amy", "studio", "amybox", "c1", "ab", 0}, {"amy", "studio", "amybox", "c2", "ce", 0}, {"amy", "studio", "amybox", "c3", "", 0}, {"amy", "studio", "amybox", "", "", 0}, {"amy", "lab", "amypad", "c1", "ab", 0},
		{"cat", "lab", "catbox", "e1", "ce", 0}, {"cat", "lab", "catbox", "e2", "be", 0},
	} {
		s.tokens = 1000 << i
		x.spots = append(x.spots, s)
	}
	email := func(account string) string { return account + "***@gmail.com" }
	devs := map[string]*dev{}
	for i, s := range x.spots {
		if devs[s.device] == nil {
			devs[s.device] = w.device(x.users[s.user], s.device)
		}
		c := w.call(100+i, s.account, "gemini-4-neon", s.tokens, 0)
		c.TS = x.at(i)
		rep := api.Report{Usage: []api.Call{c}}
		for _, o := range x.spots { // everybody is signed in to all their accounts at once
			if o.device == s.device && o.account != "" {
				rep.Accounts = append(rep.Accounts, api.Account{Key: key(o.account), Email: email(o.account), Current: true})
			}
		}
		if s.account != "" {
			share := s.pool
			if share == "" {
				share = s.account
			}
			for _, q := range w.gauges("x", w.now, .5, .5, .5, .5) {
				q.Acct = key(s.account)
				q.ResetAt += int64(slices.Index([]string{"ab", "be", "ce", "a2", "b3", "c3"}, share)) * 600
				rep.Quota = append(rep.Quota, q)
			}
		}
		if code, _ := devs[s.device].send(rep); code != 200 {
			t.Fatal(code)
		}
	}
	var ds []deviceView
	w.admn.ok("GET", "/api/devices", "", &ds)
	for _, d := range ds {
		for _, s := range x.spots {
			if s.device == d.Name {
				w.admn.ok("PUT", fmt.Sprintf("/api/admin/devices/%d", d.ID), fmt.Sprintf(`{"group":%d}`, x.groups[s.group]), nil)
				break
			}
		}
	}
	first := map[string]int64{}
	for _, p := range w.pools(w.admn, "").Pools {
		account, _, _ := strings.Cut(p.Name, "***")
		i := slices.IndexFunc(x.spots, func(s spot) bool { return s.account == account })
		if share := x.spots[i].pool; share != "" && first[share] != 0 {
			w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", p.ID), fmt.Sprintf(`{"into":%d}`, first[share]), nil)
		} else if share != "" {
			first[share] = p.ID
		}
	}
	w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", first["be"]), `{"name":"flat"}`, nil) // the others keep the name of their first account
	for _, s := range x.spots {
		x.pool[s.account] = map[string]string{"ab": email("a1"), "be": "flat", "ce": email("c2"), "": email(s.account)}[s.pool]
	}
	w.admn.ok("PUT", "/api/admin/settings", `{"pro_base":{"gemini-weekly":100}}`, nil)
	for _, p := range w.pools(w.admn, "").Pools { // everybody has a limit, and exceeds it
		limits := map[int64]map[string]float64{}
		for _, q := range p.People {
			limits[q.User] = map[string]float64{"gemini-weekly": 0}
		}
		b, _ := json.Marshal(limits)
		w.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", p.ID), `{"plan":"pro","limits":`+string(b)+`}`, nil)
	}
	return x
}

// at is when something was used at the spot with this number, which nobody used later.
func (x *town) at(spot int) int64 { return x.now.Unix() - 60 - int64(spot)*7 }

// oracle says what bob may see, straight from the description of the scopes.
type oracle struct {
	*town
	s    scopes
	only string // the one user he wants to look at, or ""
	r    *rand.Rand
}

func (o oracle) may(s spot, want rights) bool {
	if o.only != "" && o.only != s.user {
		return false
	}
	shared := s.user != "bob" && s.account != "" && slices.ContainsFunc(o.spots, func(m spot) bool { return m.user == "bob" && o.pool[m.account] == o.pool[s.account] })
	for _, part := range []struct {
		applies bool
		rights
	}{
		{true, o.s.All}, {s.user == "bob", o.s.Own}, {shared, o.s.Family}, {s.group == "studio", o.s.Group},
		{s.group == "home", o.s.Groups[o.groups["home"]]}, {s.group == "lab", o.s.Groups[o.groups["lab"]]},
	} {
		if part.applies && part.with(o.s.All).covers(want) {
			return true
		}
	}
	return false
}

// anywhere reports whether some part has these rights, even if there is nothing in it.
func (o oracle) anywhere(want rights, beyondOwn bool) bool {
	parts := []rights{o.s.All, o.s.Family, o.s.Group, o.s.Groups[o.groups["home"]], o.s.Groups[o.groups["lab"]]}
	if !beyondOwn {
		parts = append(parts, o.s.Own)
	}
	return slices.ContainsFunc(parts, func(r rights) bool { return r.with(o.s.All).covers(want) })
}

// poolName is that of the pool, unless it is the name of an account he may not know.
func (o oracle) poolName(account string) string {
	name := o.pool[account]
	known := func(a string) bool {
		o.only = ""
		return slices.ContainsFunc(o.spots, func(s spot) bool { return s.account == a && o.may(s, rights{Accounts: true}) })
	}
	owner, _, isEmail := strings.Cut(name, "***")
	if !isEmail || known(owner) {
		return name
	}
	for _, a := range []string{"a1", "a2", "b1", "b2", "b3", "c1", "c2", "c3", "e1", "e2"} {
		if o.pool[a] == name && known(a) {
			return a + "***@gmail.com"
		}
	}
	return "额度池"
}

var short = map[string]rights{"u": {Usage: true}, "q": {Quota: true}, "a": {Accounts: true}, "d": {Devices: true},
	"ua": {Usage: true, Accounts: true}, "ud": {Usage: true, Devices: true}, "uq": {Usage: true, Quota: true}, "ad": {Accounts: true, Devices: true}, "uqd": {Usage: true, Quota: true, Devices: true},
	"qa": {Quota: true, Accounts: true}, "uqa": {Usage: true, Quota: true, Accounts: true}}

func mail(account string) string {
	if account == "" {
		return "未知账号"
	}
	return account + "***@gmail.com"
}

// without drops a part of an answer.
func without(text, part string) string {
	var all map[string]json.RawMessage
	json.Unmarshal([]byte(text), &all)
	delete(all, part)
	b, _ := json.Marshal(all)
	return string(b)
}

// check asks for every page and compares it with what the oracle expects.
func (o oracle) check(t *testing.T, b *browser, query, where string) {
	t.Helper()
	get := func(path string, allowed bool, out any) (text string, ok bool) {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		code, text := b.do("GET", path+sep+query, "")
		if (code == 200) != allowed || code != 200 && code != 403 {
			t.Fatalf("%s: %s: status %d, allowed: %v", where, path, code, allowed)
		}
		if allowed {
			if err := json.Unmarshal([]byte(text), out); err != nil {
				t.Fatal(err)
			}
		}
		return text, allowed
	}
	// No name may show up in an answer that is not expected there.
	quiet := func(path, text string, expected map[string]bool) {
		t.Helper()
		for _, s := range o.spots {
			for _, name := range []string{s.device, mail(s.account), s.user} {
				if !expected[name] && strings.Contains(text, `"`+name+`"`) {
					t.Fatalf("%s: %s gives away %q: %s", where, path, name, text)
				}
			}
		}
	}

	type dim struct{ by, want string }
	wants := []dim{{"model", "u"}, {"app", "u"}, {"account", "ua"}, {"pool", "uqa"}, {"device", "ud"}, {"user", "u"}}
	allowed := func(d dim) bool { return o.anywhere(short[d.want], d.by == "user") }
	row := func(by, want string, s spot) string { // that something belongs to
		switch {
		case by == "model":
			return "Gemini 4 Neon"
		case by == "app":
			return "未区分"
		case by == "user" || !o.may(s, short[want]):
			return s.user
		case by == "device":
			return s.device
		case by == "pool" && s.account != "":
			return o.poolName(s.account)
		}
		return mail(s.account)
	}
	plain := func(name string) string { // several unnamed pools differ by their number
		if strings.HasPrefix(name, "额度池 ") {
			return "额度池"
		}
		return name
	}
	type filter struct{ by, want, key, name string }
	look := func(by, want string, only []filter) map[string][]option {
		t.Helper()
		var u usagePage
		stack := wants[o.r.IntN(len(wants))] // what the columns are divided by
		if allowed(dim{by, want}) && !allowed(stack) {
			get("/api/usage?by="+by+"&stack="+stack.by, false, nil)
			stack = wants[0]
		}
		path := "/api/usage?by=" + by + "&stack=" + stack.by
		for _, f := range only {
			path += "&" + f.by + "=" + url.QueryEscape(f.key)
		}
		text, ok := get(path, allowed(dim{by, want}), &u)
		if !ok {
			return nil
		}
		inside := func(s spot, except string) bool {
			return !slices.ContainsFunc(only, func(f filter) bool { return f.by != except && row(f.by, f.want, s) != f.name })
		}
		expected, names, total, users, everyone := map[string]int64{}, map[string]bool{}, int64(0), map[string]bool{}, map[string]bool{}
		divided, days := map[[2]string]int64{}, map[string]int64{} // parts of the rows, and of all days together
		offered := map[string]bool{}                               // by dimension and name, and whether it would show nothing
		for _, s := range o.spots {
			if !o.may(s, short["u"]) {
				continue
			}
			everyone[s.user] = true
			for _, w := range wants {
				if w.by != "user" && o.anywhere(short[w.want], false) {
					k := w.by + " " + row(w.by, w.want, s)
					empty, there := offered[k]
					offered[k] = (empty || !there) && !inside(s, w.by)
				}
			}
			if !inside(s, "") {
				continue
			}
			expected[row(by, want, s)] += s.tokens
			total += s.tokens
			users[s.user] = true
			names[row(by, want, s)] = true
			part := row(stack.by, stack.want, s)
			divided[[2]string{row(by, want, s), part}] += s.tokens
			days[part] += s.tokens
			names[part] = true
			if by != "model" { // details
				names[s.device] = names[s.device] || o.may(s, short["ud"])
				names[mail(s.account)] = names[mail(s.account)] || o.may(s, short["ua"])
			}
		}
		if len(everyone) > 1 && by != "model" {
			for name := range users {
				names[name] = true
			}
		}
		partName := map[string]string{}
		for _, x := range u.Series {
			partName[x.Key] = plain(x.Name)
		}
		got := map[string]int64{}
		for _, r := range u.Rows {
			for k, n := range r.Column.Tokens {
				divided[[2]string{plain(r.Name), partName[k]}] -= n
			}
			if _, twice := got[r.Name]; twice {
				t.Errorf("%s: %s: two rows for %s", where, path, r.Name)
			}
			got[plain(r.Name)] += r.Input
			parts := int64(0)
			for _, p := range r.Parts {
				parts += p.Input
			}
			if len(r.Parts) > 0 && parts != r.Input {
				t.Errorf("%s: %s: the parts of %s are %d of %d", where, path, r.Name, parts, r.Input)
			}
		}
		if !maps.Equal(got, expected) || u.Total.Input != total {
			t.Fatalf("%s: %s: %v (total %d), want %v (total %d)", where, path, got, u.Total.Input, expected, total)
		}
		for _, d := range u.Daily {
			for k, n := range d.Tokens {
				days[partName[k]] -= n
			}
		}
		for name, n := range days {
			if n != 0 {
				t.Fatalf("%s: %s: the part %q of the days is off by %d", where, path, name, n)
			}
		}
		for names, n := range divided {
			if n != 0 {
				t.Fatalf("%s: %s: the part %q of a row is off by %d", where, path, names, n)
			}
		}
		shown := map[string]bool{}
		for dim, list := range u.Choices {
			for _, x := range list {
				k := dim + " " + plain(x.Name)
				empty, there := shown[k]
				shown[k] = (empty || !there) && x.Empty
			}
		}
		if !maps.Equal(shown, offered) {
			t.Fatalf("%s: %s: choices %v, want %v", where, path, shown, offered)
		}
		quiet(path, without(text, "choices"), names) // those were compared one by one
		return u.Choices
	}
	for _, w := range wants {
		choices := look(w.by, w.want, nil)
		var only []filter // one, and then two of them at once
		for _, f := range o.r.Perm(len(wants)) {
			f := wants[f]
			if n := len(choices[f.by]); n > 0 && len(only) < 2 {
				if x := choices[f.by][o.r.IntN(n)]; plain(x.Name) == x.Name {
					only = append(only, filter{f.by, f.want, x.Key, x.Name})
					look(w.by, w.want, only)
				}
			}
		}
	}

	var ds []deviceView
	if text, ok := get("/api/devices", o.anywhere(short["d"], false), &ds); ok {
		expected, names, users, usage := map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, s := range o.spots {
			if o.may(s, short["d"]) {
				expected[s.device] += ""
				names[s.device], users[s.user] = true, true
				usage[s.device] = usage[s.device] || o.may(s, short["ud"])
			}
		}
		for _, s := range o.spots { // in order of the accounts
			if names[s.device] && s.account != "" && o.may(s, short["ad"]) {
				if expected[s.device] != "" {
					expected[s.device] += "、"
				}
				expected[s.device] += mail(s.account)
			}
		}
		if len(users) > 1 {
			maps.Copy(names, users)
		}
		got := map[string]string{}
		for _, d := range ds {
			got[d.Name] = d.Account
			if d.Usage != usage[d.Name] {
				t.Fatalf("%s: usage of %s: %v", where, d.Name, d.Usage)
			}
		}
		if !maps.Equal(got, expected) {
			t.Fatalf("%s: devices %v, want %v", where, got, expected)
		}
		for account := range strings.SplitSeq(strings.Join(slices.Collect(maps.Values(expected)), "、"), "、") {
			names[account] = true
		}
		quiet("/api/devices", text, names)
	}

	var as []struct {
		Name     string
		Devices  []string
		PoolName string `json:"pool_name"`
		Usage    bool
	}
	if text, ok := get("/api/accounts", o.anywhere(short["a"], false), &as); ok {
		expected, names, users, usage := map[string][]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, s := range o.spots {
			if s.account == "" || !o.may(s, short["a"]) {
				continue
			}
			name := mail(s.account)
			names[name], names[o.poolName(s.account)], users[s.user] = true, true, true
			usage[name] = usage[name] || o.may(s, short["ua"])
			if expected[name] == nil {
				expected[name] = []string{}
			}
			if o.may(s, short["ad"]) {
				expected[name] = append(expected[name], s.device)
				names[s.device] = true
			}
		}
		if len(users) > 1 {
			maps.Copy(names, users)
		}
		if len(as) != len(expected) {
			t.Fatalf("%s: accounts %v, want %v", where, as, expected)
		}
		for _, a := range as {
			short, _, _ := strings.Cut(a.Name, "***")
			if !slices.Equal(a.Devices, expected[a.Name]) || a.PoolName != o.poolName(short) || a.Usage != usage[a.Name] {
				t.Fatalf("%s: account %+v, want %v in %s", where, a, expected[a.Name], o.poolName(short))
			}
		}
		quiet("/api/accounts", text, names)
	}

	var v poolView
	if text, ok := get("/api/pools", o.anywhere(short["q"], false), &v); ok {
		everyone := o
		everyone.only = ""
		expected, names := map[string]map[string]int64{}, map[string]bool{}
		for _, s := range o.spots {
			if s.account != "" && o.may(s, short["q"]) {
				expected[o.pool[s.account]] = map[string]int64{}
				names[o.poolName(s.account)] = true
			}
		}
		for _, s := range o.spots {
			members := expected[o.pool[s.account]]
			if members == nil {
				continue
			}
			names[s.device] = names[s.device] || everyone.may(s, short["d"])
			names[mail(s.account)] = names[mail(s.account)] || everyone.may(s, short["qa"])
			if everyone.may(s, short["uqa"]) {
				members[mail(s.account)] += s.tokens
			} else if everyone.may(s, short["uq"]) {
				members[s.user] += s.tokens
				names[s.user] = true
			}
		}
		if len(v.Pools) != len(expected) {
			t.Fatalf("%s: %d pools, want %v: %s", where, len(v.Pools), expected, text)
		}
		// Of the limits he only knows his own, where he may see all that counts for it.
		limits := map[string]int64{}
		for _, s := range o.spots {
			if pool := o.pool[s.account]; s.user == "bob" && expected[pool] != nil {
				limits[pool] += s.tokens
			}
		}
		for _, s := range o.spots {
			if s.user == "bob" && !everyone.may(s, short["uq"]) {
				delete(limits, o.pool[s.account])
			}
		}
		names["bob"] = names["bob"] || len(limits) > 0
		known := map[string]int64{}
		for _, l := range v.Limits {
			if l.Name != "bob" || !l.Over || l.Limit != 0 {
				t.Fatalf("%s: limit %+v", where, l)
			}
			known[l.PoolName] = int64(l.Used*100*1e6/3 + .5)
		}
		for pool, tokens := range limits {
			i := slices.IndexFunc(o.spots, func(s spot) bool { return s.account != "" && o.pool[s.account] == pool && s.user == "bob" })
			name := everyone.poolName(o.spots[i].account)
			for shown := range known {
				if name == "额度池" && strings.HasPrefix(shown, "额度池 ") && known[shown] == tokens {
					name = shown
				}
			}
			if known[name] != tokens {
				t.Fatalf("%s: limits %v, want %d for %s", where, known, tokens, name)
			}
			delete(known, name)
		}
		if len(known) > 0 {
			t.Fatalf("%s: he is told the limits %v", where, known)
		}
		for _, p := range v.Pools {
			g := p.gauge("gemini-weekly")
			got := map[string]int64{}
			for _, m := range g.Members {
				got[m.Name] += int64(m.USD*1e6/3 + .5)
			}
			last := map[string]int64{} // when each of them was used
			for i, s := range o.spots {
				if s.account == "" || !everyone.may(s, short["uq"]) || everyone.poolName(s.account) != p.Name {
					continue
				}
				name := s.user
				if everyone.may(s, short["uqa"]) {
					name = mail(s.account)
				}
				last[name] = max(last[name], o.at(i))
			}
			people := map[string]int64{}
			for _, q := range p.People {
				people[q.Name] = q.Last
				if q.Owner != "" || q.User != 0 && q.User != o.users["bob"] {
					t.Fatalf("%s: person %+v", where, q)
				}
			}
			if len(people) != len(got) || !strings.HasPrefix(p.Name, "额度池 ") && !maps.Equal(people, last) {
				t.Fatalf("%s: people of %s %v, want %v", where, p.Name, people, last)
			}
			match := slices.ContainsFunc(slices.Collect(maps.Keys(expected)), func(pool string) bool {
				i := slices.IndexFunc(o.spots, func(s spot) bool { return s.account != "" && o.pool[s.account] == pool })
				name := everyone.poolName(o.spots[i].account)
				return (p.Name == name || name == "额度池" && strings.HasPrefix(p.Name, "额度池 ")) && maps.Equal(got, expected[pool])
			})
			if !match || p.SameAs != 0 || len(p.Odd) > 0 || len(got) == 0 && (g.CapacityUSD != 0 || g.OtherUSD != 0) {
				t.Fatalf("%s: pool %s with %v, want one of %v", where, p.Name, got, expected)
			}
		}
		quiet("/api/pools", text, names)
	}

	// The running windows tell about the quota, so that all names take the right to see it.
	for _, by := range []dim{{"model", "u"}, {"account", "uqa"}, {"device", "uqd"}, {"pool", "uqa"}, {"user", "u"}} {
		var u struct {
			Total   sum
			Rows    []usageRow
			Cycles  []cycle
			Outside []string
		}
		path := "/api/usage?cycle=weekly&by=" + by.by + "&stack=" + by.by
		old := map[string]string{"account": "ua", "device": "ud", "pool": "uqa"}[by.by] // that of the page as a whole
		text, ok := get(path, o.anywhere(short["uq"], false) && (by.by != "user" || o.anywhere(short["u"], true)) && (old == "" || o.anywhere(short[old], false)), &u)
		if !ok {
			continue
		}
		names, rows, outside, total := map[string]bool{}, map[string]int64{}, map[string]bool{}, int64(0)
		for _, s := range o.spots {
			if !o.may(s, short["uq"]) {
				continue
			}
			names[s.device], names[mail(s.account)] = names[s.device] || o.may(s, short["uqd"]), names[mail(s.account)] || o.may(s, short["uqa"])
			names[s.user] = true // sums, and rows with several users
			if s.account == "" {
				outside[map[bool]string{true: mail(""), false: s.user}[o.may(s, short["uqa"])]] = true
				continue
			}
			names[o.poolName(s.account)] = true
			total += s.tokens
			rows[row(by.by, by.want, s)] += s.tokens
		}
		got := map[string]int64{}
		for _, r := range u.Rows {
			got[plain(r.Name)] += r.Input
		}
		if u.Total.Input != total || !maps.Equal(got, rows) || (len(u.Cycles) == 0) != (total == 0) || !slices.Equal(u.Outside, slices.Sorted(maps.Keys(outside))) {
			t.Fatalf("%s: %s: %d in %v and %v, without %v, want %d in %v, without %v", where, path, u.Total.Input, got, u.Cycles, u.Outside, total, rows, outside)
		}
		quiet(path, text, names)
	}

	// The overview has the same weeks, one pool at a time.
	var most struct {
		Cycle   string
		Outside []string
		Total   sum
		Pools   []struct {
			Name, By string
			Total    sum
			Rows     []usageRow
		}
	}
	if text, ok := get("/api/spending", o.anywhere(short["u"], false), &most); ok {
		var expected []string
		names, outside := map[string]bool{}, map[string]bool{}
		for _, want := range []string{"uq", "u"} { // what counts, and then what does if there is no such thing
			if want == "u" && o.anywhere(short["uq"], false) && (len(expected) > 0 || len(outside) == 0) {
				break
			}
			pools, users, accounts := map[string]map[string]int64{}, map[string]bool{}, map[string]map[string]bool{}
			for _, s := range o.spots {
				if !o.may(s, short[want]) {
					continue
				}
				users[s.user], names[s.user] = true, true
				if want == "uq" && s.account == "" {
					outside[row("account", "uqa", s)] = true
					continue
				}
				pool := ""
				if want == "uq" {
					pool = o.poolName(s.account)
					names[pool] = true
					if pool == "额度池" {
						pool += o.pool[s.account]
					}
				}
				if pools[pool] == nil {
					pools[pool], accounts[pool] = map[string]int64{}, map[string]bool{}
				}
				pools[pool][s.user] += s.tokens
				pools[pool][" "+row("account", want+"a", s)] += s.tokens
				accounts[pool][row("account", want+"a", s)] = true
			}
			for pool, sums := range pools {
				by, total := "model", int64(0)
				for name, tokens := range sums {
					if !strings.HasPrefix(name, " ") {
						total += tokens
					}
				}
				rows := map[string]int64{"Gemini 4 Neon": total}
				if len(users) > 1 {
					by = "user"
				} else if len(accounts[pool]) > 1 {
					by = "account"
				}
				for name, tokens := range sums {
					if account, named := strings.CutPrefix(name, " "); by != "model" && named == (by == "account") {
						delete(rows, "Gemini 4 Neon")
						rows[account] = tokens
						names[account] = true
					}
				}
				if strings.HasPrefix(pool, "额度池") {
					pool = "额度池"
				}
				expected = append(expected, fmt.Sprint(pool, by, total, rows))
			}
		}
		got := []string{}
		for _, p := range most.Pools {
			rows := map[string]int64{}
			for _, r := range p.Rows {
				rows[r.Name] += r.Input
			}
			got = append(got, fmt.Sprint(plain(p.Name), p.By, p.Total.Input, rows))
		}
		slices.Sort(got)
		slices.Sort(expected)
		if most.Cycle == "" {
			outside = nil
		}
		if len(expected) == 0 && len(got) == 1 && most.Cycle == "" {
			t.Fatalf("%s: %v on the overview", where, got)
		}
		if !slices.Equal(got, expected) || !slices.Equal(most.Outside, slices.Sorted(maps.Keys(outside))) {
			t.Fatalf("%s: overview %v without %v, want %v without %v", where, got, most.Outside, expected, outside)
		}
		for name := range outside {
			names[name] = true
		}
		quiet("/api/spending", text, names)
	}

	var me struct {
		Can   rights
		Dims  []string
		Users []choice
	}
	if text, ok := get("/api/me", true, &me); ok {
		users := map[string]bool{}
		for _, s := range o.spots {
			users[s.user] = users[s.user] || o.may(s, short["u"]) || o.may(s, short["q"]) || o.may(s, short["a"]) || o.may(s, short["d"])
		}
		want := rights{o.anywhere(short["u"], false), o.anywhere(short["q"], false), o.anywhere(short["a"], false), o.anywhere(short["d"], false)}
		for _, u := range me.Users {
			if !users[u.Name] {
				t.Fatalf("%s: may look at %s: %s", where, u.Name, text)
			}
			delete(users, u.Name)
		}
		maps.DeleteFunc(users, func(_ string, seen bool) bool { return !seen })
		if me.Can != want || len(users) > 0 {
			t.Fatalf("%s: %s, missing %v", where, text, users)
		}
	}
}

func TestScopes(t *testing.T) {
	x := newTown(t)
	bob := x.users["bob"]
	r := rand.New(rand.NewPCG(1, 2))
	letters := func(n int) (out string) {
		for i, l := range "uqad" {
			if n>>i&1 > 0 {
				out += string(l)
			}
		}
		return
	}
	texts := []string{"", "own=uqad family=uq", "own=uqad family=uq group=u", fmt.Sprintf("own=uqad family=uq %d=uad", x.groups["lab"]), "all=uqad", "own=uqad all=u"}
	for n := range 16 { // each part alone, with everything that can be ticked
		for _, part := range []string{"own", "family", "group", fmt.Sprint(x.groups["lab"]), "all"} {
			texts = append(texts, part+"="+letters(n))
		}
	}
	rounds := 150
	if testing.Short() {
		rounds = 20
	}
	for range rounds {
		text := ""
		for _, part := range []string{"own", "family", "group", fmt.Sprint(x.groups["home"]), fmt.Sprint(x.groups["lab"]), "all"} {
			if n := r.IntN(16); r.IntN(3) > 0 && (part != "all" || r.IntN(3) == 0) {
				text += " " + part + "=" + letters(n)
			}
		}
		texts = append(texts, text)
	}
	for i, text := range texts {
		x.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", bob), "{"+see(text)+"}", nil)
		o := oracle{town: x, r: r}
		json.Unmarshal([]byte("{"+see(text)+"}"), &struct {
			Scopes *scopes `json:"scopes"`
		}{&o.s})
		o.check(t, x.bob, "", text)
		if i%3 == 0 {
			o.check(t, x.admn, fmt.Sprintf("as=%d", bob), text+" (preview)")
		}
		if i%3 == 1 {
			o.only = []string{"bob", "amy", "cat", "boss"}[i/3%4]
			user := x.users[o.only]
			if o.only == "boss" {
				user = 1
			}
			o.check(t, x.bob, fmt.Sprintf("user=%d", user), text+" (only "+o.only+")")
		}
	}
	t.Log(len(texts), "sets of rights")
}

// The example this was made for: everything about the own devices, the family in sums, and one
// group in detail but without its quota.
func TestScopesOfAFamilyMember(t *testing.T) {
	x := newTown(t)
	x.admn.ok("PUT", fmt.Sprintf("/api/admin/users/%d", x.users["bob"]), "{"+see(fmt.Sprintf("own=uqad family=uq %d=uad", x.groups["home"]))+"}", nil)
	rows, _ := x.usage(x.bob, "by=account")
	names := slices.Sorted(maps.Keys(rows))
	// Amy uses three accounts, of which only one shares a quota with him. The same goes for Cat.
	if fmt.Sprint(names) != "[a1***@gmail.com a2***@gmail.com amy b1***@gmail.com b2***@gmail.com b3***@gmail.com boss cat]" ||
		rows["amy"].Input != x.of("amybox", "c1")+x.of("amypad", "c1") || rows["cat"].Input != x.of("catbox", "e2") {
		t.Errorf("%v %+v", names, rows)
	}
	if rows["boss"].Input != x.of("bossnas", "a1") || rows["a1***@gmail.com"].Input != x.of("bossbox", "a1") {
		t.Errorf("the group shows its accounts, the family does not: %+v", rows)
	}
	if got := rows["amy"].parts(); got != "||未区分="+fmt.Sprint(rows["amy"].Input) && got != "" {
		t.Error("devices of the family:", got)
	}
	rows, _ = x.usage(x.bob, "by=user")
	if len(rows) != 4 || rows["boss"].Input != x.of("bossbox", "a1")+x.of("bossbox", "a2")+x.of("bossnas", "a1") {
		t.Errorf("%+v", rows)
	}
	v := x.world.pools(x.bob, "")
	members := map[string]string{}
	for _, p := range v.Pools {
		var out []string
		for _, m := range p.gauge("gemini-weekly").Members {
			out = append(out, m.Name)
		}
		slices.Sort(out)
		members[p.Name] = strings.Join(out, " ")
	}
	if len(members) != 3 || members["a1***@gmail.com"] != "amy b1***@gmail.com boss" || members["flat"] != "b2***@gmail.com cat" || members["b3***@gmail.com"] != "b3***@gmail.com" {
		t.Errorf("%v", members)
	}
	var ds []deviceView
	x.bob.ok("GET", "/api/devices", "", &ds)
	if len(ds) != 3 || ds[0].Name != "bossbox" || ds[0].Owner != "boss" {
		t.Errorf("%+v", ds)
	}
}

func (x *town) of(device, account string) int64 {
	return x.spots[slices.IndexFunc(x.spots, func(s spot) bool { return s.device == device && s.account == account })].tokens
}

// Devices and accounts can appear while an answer is being put together.
func TestNewDeviceDuringARequest(t *testing.T) {
	x := newTown(t)
	ctx := t.Context()
	g, err := x.s.sight(ctx, &Viewer{Admin: true, Scopes: scopes{All: everything}})
	if err != nil {
		t.Fatal(err)
	}
	late, now := x.device(0, "late"), x.now.Unix()
	late.send(api.Report{Accounts: []api.Account{acct("new", true)}, Usage: []api.Call{x.call(999, "new", "gemini-4-neon", 5, 0)}})
	for _, by := range x.admn.dims(t) {
		a, err := x.s.axis(ctx, g, by, rights{Usage: true})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		err = x.s.cells(ctx, g, rights{Usage: true}, now-86400, now+300, nil, "0", nil, func(c cell) {
			if k := a.key(c); a.names[k] == "" {
				t.Errorf("%s: no name for %s", by, k)
			}
			g.parts(by, rights{Usage: true})(c)
			n++
		})
		if err != nil || n != len(x.spots) {
			t.Errorf("%s: %d cells, %v", by, n, err)
		}
	}
	if g.accountName(12345) != "未知账号" {
		t.Error(g.accountName(12345))
	}
}

func (b *browser) dims(t *testing.T) []string {
	var me struct{ Dims []string }
	if b.ok("GET", "/api/me", "", &me); len(me.Dims) != 7 {
		t.Error(me.Dims)
	}
	return me.Dims
}

// Rights for a group end with the group, and those for the own group move with the user.
func TestScopesAndGroups(t *testing.T) {
	x := newTown(t)
	path := fmt.Sprintf("/api/admin/users/%d", x.users["bob"])
	stored := func() scopes {
		var us []struct {
			Username string
			Scopes   scopes
		}
		x.admn.ok("GET", "/api/admin/users", "", &us)
		return us[slices.IndexFunc(us, func(u struct {
			Username string
			Scopes   scopes
		}) bool {
			return u.Username == "bob"
		})].Scopes
	}
	if s := stored(); s.Own != everything || s.Family != (rights{}) || s.Group != (rights{}) || s.All != (rights{}) {
		t.Errorf("a new sub-user sees everything about the own devices and nothing else: %+v", s)
	}
	x.admn.ok("PUT", path, "{"+see(fmt.Sprintf("group=u %d=ud %d=uq 99=uqad", x.groups["home"], x.groups["lab"]))+"}", nil)
	if s := stored(); len(s.Groups) != 2 || s.Groups[x.groups["lab"]] != (rights{Usage: true, Quota: true}) {
		t.Errorf("%+v", s)
	}
	x.admn.ok("PUT", path, `{"device_limit":7}`, nil)
	if s := stored(); len(s.Groups) != 2 || !s.Group.Usage {
		t.Errorf("changed although it was not sent: %+v", s)
	}
	x.admn.ok("PUT", path, fmt.Sprintf(`{"group":%d}`, x.groups["lab"]), nil)
	if s := stored(); len(s.Groups) != 1 || s.Groups[x.groups["home"]] != (rights{Usage: true, Devices: true}) || s.Group != (rights{Usage: true}) {
		t.Errorf("the own group has a line of its own: %+v", s)
	}
	x.admn.ok("PUT", path, `{"scopes":{"family":{"usage":true}}}`, nil)
	if s := stored(); len(s.Groups) != 0 || s.Group != (rights{}) || s.Own != (rights{}) || s.Family != (rights{Usage: true}) {
		t.Errorf("rights that were not sent are still there: %+v", s)
	}
}

// A pool is first named after an account. Once that one is called differently or has left, the pool
// must not go on telling its name to those who may not know it.
func TestPoolsForgetNames(t *testing.T) {
	h := newHome(t)
	var as []account
	h.admn.ok("GET", "/api/accounts", "", &as)
	own := as[slices.IndexFunc(as, func(a account) bool { return a.Name == "own***@gmail.com" })].ID
	pool := h.pool("own")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", h.pool("solo")), fmt.Sprintf(`{"into":%d}`, pool), nil)
	check := func(when, want string) {
		t.Helper()
		for _, p := range h.pools(h.admn, "").Pools {
			if p.ID == pool && p.Name != want {
				t.Errorf("%s: %q, want %q", when, p.Name, want)
			}
		}
		for _, path := range []string{"/api/pools", "/api/accounts", "/api/usage?by=pool&cycle=weekly"} {
			_, text := h.bob.do("GET", path, "")
			for _, name := range []string{"own***", "office", "study"} {
				if strings.Contains(text, name) {
					t.Errorf("%s: bob sees %s in %s", when, name, path)
				}
			}
		}
	}
	change := func(body string) { h.admn.ok("PUT", fmt.Sprintf("/api/admin/accounts/%d", own), body, nil) }
	check("together", "own***@gmail.com")
	change(`{"alias":"office"}`)
	check("with an alias", "office")
	change(`{"alias":"study"}`)
	check("with another one", "study")
	change(`{"alias":""}`)
	check("without", "own***@gmail.com")
	change(`{"alias":"study"}`)
	change(`{"pool":0}`)
	check("moved out", "solo***@gmail.com")
	h.s.db.Exec(`UPDATE pools SET name='study' WHERE id=?`, pool)
	check("moved out by 0.2.5", "study")

	mac := h.device(0, "mac") // the only one that knows this account
	mac.send(api.Report{Accounts: []api.Account{{Key: key("aunt"), Email: "aunt***@gmail.com", Current: true}}, Quota: []api.Reading{
		{Acct: key("aunt"), Bucket: "gemini-weekly", Window: "weekly", Remaining: .5, ResetAt: h.now.Add(time.Hour).Unix(), At: h.now.Unix()}}})
	aunt := h.pool("aunt")
	h.admn.ok("PUT", fmt.Sprintf("/api/admin/pools/%d", pool), fmt.Sprintf(`{"into":%d}`, aunt), nil)
	var ds []deviceView
	h.admn.ok("GET", "/api/devices", "", &ds)
	for _, query := range []string{"", "?data=1"} {
		h.admn.ok("DELETE", fmt.Sprintf("/api/admin/devices/%d%s", ds[2].ID, query), "", nil)
	}
	if pool = aunt; h.pool("solo") != aunt {
		t.Error("deleted with its device")
	}
}
