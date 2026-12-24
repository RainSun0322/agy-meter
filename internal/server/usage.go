package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"agy-meter/internal/api"
)

type tokens struct {
	Calls      int64 `json:"calls"`
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Thinking   int64 `json:"thinking"`
}

// Total counts every token once; Thinking is part of Output.
func (t tokens) Total() int64 { return t.Input + t.CacheRead + t.CacheWrite + t.Output }

func (t *tokens) add(o tokens) {
	t.Calls += o.Calls
	t.Input += o.Input
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.Output += o.Output
	t.Thinking += o.Thinking
}

type sum struct {
	tokens
	USD      float64 `json:"usd"`
	Unpriced int64   `json:"unpriced,omitempty"` // tokens of models without a price
}

func (s *sum) add(t tokens, r rate, priced bool) {
	s.tokens.add(t)
	if priced {
		s.USD += r.cost(t)
	} else {
		s.Unpriced += t.Total()
	}
}

const (
	slot      = 300 // usage is stored in five-minute slots
	acctNone  = 0
	acctByKey = -1 // calls billed to a personal Gemini API key
)

// apps are the programs that agy runs in. Their positions are stored in the database.
var apps = []struct{ key, name string }{
	{"", "未区分"}, {api.AppCLI, "终端"}, {api.AppDesk, "App / IDE"}, {api.AppIDE, "旧版 IDE"}, {api.AppVSCode, "VS Code 扩展"},
	{api.AppVS, "Visual Studio 扩展"}, {api.AppT3, "T3 Code"}, {api.AppACP, "其他编辑器"},
}

func appCode(key string) int {
	for i, a := range apps {
		if a.key == key {
			return i
		}
	}
	return 0
}

// cell is a sum of calls that share the requested key, their origin, the model and the price.
type cell struct {
	key    int64
	who    [3]int64 // account, device and program
	model  string
	id     string // under which the model was recorded
	tokens tokens
	rate   rate
	priced bool
}

// cells sums up the usage in [from, to) that may be seen with the given rights, and passes it
// on piece by piece, because there can be many. The key is an expression over the usage table,
// such as one for the day, or "0". Usage is always split by model and price, so that costs add
// up exactly. A nil accounts slice means all of them.
func (s *Server) cells(ctx context.Context, g *sight, want rights, from, to int64, key string, accounts []int64, each func(cell)) error {
	epoch, args := "0", []any{}
	bounds := append([]int64{from}, s.prices.changes(from, to)...)
	for _, b := range bounds[1:] {
		epoch += "+(t>=?)"
		args = append(args, b)
	}
	cond, more := g.where(want)
	q := `SELECT ` + key + `,account_id,device_id,app,model,tier,` + epoch + `,sum(calls),sum(input),sum(cache_read),sum(cache_write),sum(output),sum(thinking) FROM usage WHERE t>=? AND t<? AND ` + cond
	args = append(append(args, from, to), more...)
	if accounts != nil {
		q += ` AND account_id IN (` + marks(len(accounts)) + `)`
		for _, id := range accounts {
			args = append(args, id)
		}
	}
	rows, err := s.db.QueryContext(ctx, q+` GROUP BY 1,2,3,4,5,6,7`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c cell
		var tier, ep int
		t := &c.tokens
		if err := rows.Scan(&c.key, &c.who[0], &c.who[1], &c.who[2], &c.id, &tier, &ep, &t.Calls, &t.Input, &t.CacheRead, &t.CacheWrite, &t.Output, &t.Thinking); err != nil {
			return err
		}
		if g.devices[c.who[1]] == nil {
			continue // the device was added a moment ago; the next answer will have it
		}
		c.model = s.mainModel(c.id)
		var p price
		p, c.priced = s.prices.at(c.model, bounds[ep], tier)
		c.rate = p.rate
		each(c)
	}
	return rows.Err()
}

// dayKey returns an expression for the local day, or for half hours where the offset
// changes within the range, together with a function that names the day of a key.
func dayKey(from, to time.Time) (expr string, day func(key int64) string) {
	loc := from.Location()
	_, off := from.Zone()
	for t := from; !t.After(to); t = t.AddDate(0, 0, 1) {
		if _, o := t.Zone(); o != off {
			return `t/1800`, func(k int64) string { return time.Unix(k*1800, 0).In(loc).Format(time.DateOnly) }
		}
	}
	return fmt.Sprintf(`(t+%d)/86400`, off), func(k int64) string { return time.Unix(k*86400, 0).UTC().Format(time.DateOnly) }
}

func (s *Server) location(ctx context.Context) *time.Location {
	var name string
	if setting(ctx, s.db, "timezone", &name) == nil && name != "" {
		if l, err := time.LoadLocation(name); err == nil {
			return l
		}
	}
	return time.Local
}

type usageRow struct {
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
	sum
	// Parts splits a model by the ids it was recorded under, if there are several, and
	// anything else by account, device and program.
	Parts []*usageRow `json:"parts,omitempty"`
	Daily []*dayRow   `json:"daily,omitempty"` // for the rows that a request names as open

	User    string `json:"user,omitempty"`
	Account string `json:"account,omitempty"`
	Device  string `json:"device,omitempty"`
	App     string `json:"app,omitempty"`
}

type dayRow struct {
	Day    string           `json:"day"`
	Tokens map[string]int64 `json:"tokens"`
	USD    float64          `json:"usd"`
}

// calendar returns an entry for each day of a chart up to now, and a function that adds usage
// to them. That one reports whether the day is there.
func calendar(from, to, now time.Time) (days []*dayRow, add func(day string, c cell) bool) {
	days = []*dayRow{} // there are none in the future
	index := map[string]*dayRow{}
	for t := from; t.Before(to) && !t.After(now); t = t.AddDate(0, 0, 1) {
		row := &dayRow{Day: t.Format(time.DateOnly), Tokens: map[string]int64{}}
		index[row.Day] = row
		days = append(days, row)
	}
	return days, func(day string, c cell) bool {
		row := index[day]
		if row == nil {
			return false
		}
		row.Tokens[c.model] += c.tokens.Total()
		if c.priced {
			row.USD += c.rate.cost(c.tokens)
		}
		return true
	}
}

// Dimensions that usage can be split by, and what it takes to see the names in them. Usage
// that may only be seen without those names is summed up by user, so that nothing gives them
// away one by one.
var dimensions = []dimension{
	{"model", rights{Usage: true}},
	{"account", rights{Usage: true, Accounts: true}},
	{"pool", rights{Usage: true, Accounts: true, Quota: true}},
	{"device", rights{Usage: true, Devices: true}},
	{"app", rights{Usage: true}},
	{"user", rights{Usage: true}},
	{"group", rights{Usage: true}},
}

type dimension struct {
	by   string
	want rights
}

// dims lists the dimensions someone may use.
func (v *Viewer) dims() []string {
	out := []string{}
	for _, d := range dimensions {
		switch {
		case !v.may(d.want):
		case d.by == "group" && !v.Admin:
		case d.by == "user" && !allow(v.Scopes.others(), d.want):
		default:
			out = append(out, d.by)
		}
	}
	return out
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	by, dims := cmp.Or(r.FormValue("by"), "model"), v.dims()
	if !slices.Contains(dims, by) {
		return errForbidden
	}
	ctx, loc, now := r.Context(), s.location(r.Context()), s.now()
	g, err := s.sight(ctx, v)
	if err != nil {
		return err
	}
	from, to, chart, err := period(r, now.In(loc))
	if err != nil {
		return err
	}
	filters, err := s.filters(ctx, g, dims, r.Form)
	if err != nil {
		return err
	}
	split, err := s.axis(ctx, g, by)
	if err != nil {
		return err
	}
	model, err := s.axis(ctx, g, "model")
	if err != nil {
		return err
	}
	var total sum
	partOf := g.parts(by)
	rows := map[string]*usageRow{}
	models := map[string]string{}
	missing := map[string]bool{}
	count := func(c cell) {
		if !filters.pass(c) {
			return
		}
		k := split.key(c)
		if rows[k] == nil {
			rows[k] = &usageRow{Key: k, Name: split.name(k)}
		}
		rows[k].add(c.tokens, c.rate, c.priced)
		part := partOf(c)
		i := slices.IndexFunc(rows[k].Parts, func(p *usageRow) bool { return p.Key == part.Key })
		if i < 0 {
			i = len(rows[k].Parts)
			rows[k].Parts = append(rows[k].Parts, &part)
		}
		rows[k].Parts[i].add(c.tokens, c.rate, c.priced)
		total.add(c.tokens, c.rate, c.priced)
		models[c.model] = model.name(c.model)
		if !c.priced {
			missing[models[c.model]] = true
		}
	}
	expr, dayOf := dayKey(chart, to)
	daily, add := calendar(chart, to, now)
	open := map[string]func(string, cell) bool{} // rows that want a chart, too; made when needed
	for _, k := range r.Form["open"] {
		open[k] = nil
	}
	draw := func(c cell) {
		day := dayOf(c.key)
		if !filters.pass(c) || !add(day, c) {
			return
		}
		models[c.model] = model.name(c.model)
		k := split.key(c)
		if add, wanted := open[k]; wanted && rows[k] != nil {
			if add == nil {
				rows[k].Daily, add = calendar(chart, to, now)
				open[k] = add
			}
			add(day, c)
		}
	}
	seen, each := rights{Usage: true}, func(c cell) { count(c); draw(c) }
	if chart.Before(from) { // the chart has days that do not count
		if err := s.cells(ctx, g, seen, from.Unix(), to.Unix(), "0", nil, count); err != nil {
			return err
		}
		each = draw
	}
	if err := s.cells(ctx, g, seen, chart.Unix(), to.Unix(), expr, nil, each); err != nil {
		return err
	}
	bySize := func(a, b *usageRow) int {
		return cmp.Or(cmp.Compare(b.Total(), a.Total()), cmp.Compare(a.Key, b.Key))
	}
	list := slices.AppendSeq([]*usageRow{}, maps.Values(rows))
	slices.SortFunc(list, bySize)
	for _, row := range list {
		if len(row.Parts) == 1 && (row.Parts[0].Key == row.Key || row.Parts[0].Key == "") {
			row.Parts = nil // says no more than the row itself
		}
		for _, p := range row.Parts {
			if by == "model" {
				p.Name = label(p.Key, split.names[p.Key])
			}
		}
		slices.SortFunc(row.Parts, bySize)
	}
	date := func(t time.Time) string { return t.In(loc).Format(time.DateOnly) }
	return reply(w, map[string]any{"by": by, "from": date(from), "to": date(to.Add(-time.Second)), "today": date(now),
		"total": total, "rows": list, "daily": daily, "models": models, "unpriced": slices.Sorted(maps.Keys(missing)),
		"choices": filters.choices(), "timezone": loc.String()})
}

const maxDays = 3660

// period reads the dates to sum up: the last few days, or from one date to another. The
// chart starts earlier when there are only a few days, because a single column says little.
func period(r *http.Request, now time.Time) (from, to, chart time.Time, err error) {
	loc := now.Location()
	y, m, d := now.Date()
	midnight := func(day int) time.Time { return time.Date(y, m, day, 0, 0, 0, 0, loc) }
	if a, b := r.FormValue("from"), r.FormValue("to"); a != "" || b != "" {
		from, err = time.ParseInLocation(time.DateOnly, a, loc)
		if err == nil {
			to, err = time.ParseInLocation(time.DateOnly, b, loc)
		}
		if err != nil || to.Before(from) || to.Sub(from) > maxDays*24*time.Hour {
			return from, to, chart, bad("日期范围无效")
		}
		return from, to.AddDate(0, 0, 1), from, nil
	}
	days, _ := strconv.Atoi(r.FormValue("days"))
	if days < 1 || days > maxDays {
		days = 7
	}
	return midnight(d - days + 1), midnight(d + 1), midnight(d - max(days, 7) + 1), nil
}

// parts returns how a row is split further. Nothing appears there that the viewer may not
// see, or that the row already says.
func (g *sight) parts(by string) func(cell) usageRow {
	mixed := by != "user" && by != "account" && by != "device" && len(g.users(rights{Usage: true})) > 1 // rows with more than one user
	return func(c cell) usageRow {
		if by == "model" {
			return usageRow{Key: c.id}
		}
		p, account, device := usageRow{}, c.who[0], c.who[1]
		if mixed {
			p.User = g.devices[device].owner
		}
		if by != "account" && g.cell(account, device, rights{Usage: true, Accounts: true}) {
			p.Account = g.accountName(account)
		}
		if by != "device" && g.cell(account, device, rights{Usage: true, Devices: true}) {
			p.Device = g.devices[device].name
		}
		if by != "app" {
			p.App = appName(c.who[2])
		}
		if p.Key = strings.Join([]string{p.User, p.Account, p.Device, p.App}, "|"); p.Key == "|||" {
			p.Key = ""
		}
		return p
	}
}

func appName(code int64) string {
	if code < 0 || code >= int64(len(apps)) {
		code = 0
	}
	return apps[code].name
}

func (g *sight) accountName(id int64) string {
	if a := g.accounts[id]; a != nil {
		return a.Name
	}
	if id == acctByKey {
		return "Gemini API key"
	}
	return "未知账号"
}

// userKey identifies the row of the user that a device belongs to.
func (g *sight) userKey(device int64) string {
	return "u" + strconv.FormatInt(g.devices[device].user, 10)
}

// axis tells the rows of a dimension apart.
type axis struct {
	by    string
	key   func(cell) string
	names map[string]string // of the rows, once key has returned them
}

func (a *axis) name(key string) string {
	if a.by == "model" && a.names[key] == "" {
		return pretty(key)
	}
	return cmp.Or(a.names[key], key)
}

func (s *Server) axis(ctx context.Context, g *sight, by string) (*axis, error) {
	if by == "model" {
		names, err := s.modelNames(ctx)
		return &axis{by, func(c cell) string { return c.model }, names}, err
	}
	names := map[string]string{}
	for _, d := range g.devices {
		names["u"+strconv.FormatInt(d.user, 10)] = d.owner
	}
	number := func(id int64, name string) string {
		k := strconv.FormatInt(id, 10)
		names[k] = name
		return k
	}
	var id func(account, device, app int64) string
	switch by {
	case "account":
		id = func(account, _, _ int64) string { return number(account, g.accountName(account)) }
	case "device":
		id = func(_, device, _ int64) string { return number(device, g.devices[device].name) }
	case "app":
		id = func(_, _, app int64) string { return number(app, appName(app)) }
	case "user":
		id = func(_, device, _ int64) string { return g.userKey(device) }
	case "pool":
		pools, err := s.poolNames(ctx, g)
		if err != nil {
			return nil, err
		}
		id = func(account, _, _ int64) string {
			if a := g.accounts[account]; a != nil {
				return number(a.Pool, pools[a.Pool])
			}
			return number(account, g.accountName(account)) // these are below 1, unlike any pool
		}
	case "group":
		groups := map[int64]string{}
		all, err := s.groups(ctx)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			groups[x.ID] = x.Name
		}
		id = func(_, device, _ int64) string {
			return number(g.devices[device].group, groups[g.devices[device].group])
		}
	}
	want := dimensions[slices.IndexFunc(dimensions, func(d dimension) bool { return d.by == by })].want
	return &axis{by, func(c cell) string {
		account, device, app := c.who[0], c.who[1], c.who[2]
		if !g.cell(account, device, want) {
			return g.userKey(device)
		}
		return id(account, device, app)
	}, names}, nil
}

func (s *Server) modelNames(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model,name FROM models`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		if n == k {
			n = pretty(k)
		}
		out[k] = n
	}
	return out, rows.Err()
}
