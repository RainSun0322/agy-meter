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
	USD      float64 `json:"usd"`                // at API prices
	Weighted float64 `json:"weighted"`           // the same times the factor of each model
	Unpriced int64   `json:"unpriced,omitempty"` // tokens of models without a price
}

func (s *sum) add(c cell) {
	s.tokens.add(c.tokens)
	s.USD += c.usd
	s.Weighted += c.weighted()
	if !c.priced {
		s.Unpriced += c.tokens.Total()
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
	cycle  *cycle   // that it was used in, if that was asked for and is known
	model  string
	id     string // under which the model was recorded
	tokens tokens
	usd    float64 // at API prices
	factor float64 // how many times that counts
	priced bool
}

// weighted is the cost that a quota is charged with.
func (c *cell) weighted() float64 { return c.usd * c.factor }

// cells sums up the usage in [from, to) that may be seen with the given rights, and passes it
// on piece by piece, because there can be many. The key is an expression over the usage table,
// such as one for the day, or "0". Usage is always split by model and price, so that costs add
// up exactly. A nil accounts slice means all of them. What an account used outside its cycle is left
// out.
func (s *Server) cells(ctx context.Context, g *sight, want rights, from, to int64, within cycles, key string, accounts []int64, each func(cell)) error {
	factor, err := s.factors(ctx)
	if err != nil {
		return err
	}
	epoch, args := "0", []any{}
	bounds := append([]int64{from}, s.prices.changes(from, to)...)
	for _, x := range within {
		if x == nil {
			continue
		}
		for _, t := range []int64{x.start(), x.end()} {
			if from < t && t < to {
				bounds = append(bounds, t)
			}
		}
	}
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)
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
		x, known := within[spender{c.who[0], family(c.model)}]
		if known && (x == nil || bounds[ep] < x.start() || bounds[ep] >= x.end()) {
			continue
		}
		if known && !x.lost {
			c.cycle = x
		}
		p, priced := s.prices.at(c.model, bounds[ep], tier)
		c.usd, c.factor, c.priced = p.cost(*t), factor.of(c.model), priced
		each(c)
	}
	return rows.Err()
}

// barKey returns an expression for the bar of a chart that usage belongs to, together with a
// function that names the bar of a key.
func barKey(from, to time.Time, unit string) (expr string, bar func(key int64) string) {
	loc := from.Location()
	if unit != byDay { // no offset is finer than a quarter
		return `t/900`, func(k int64) string { return time.Unix(k*900, 0).In(loc).Format(unit) }
	}
	if _, end := from.ZoneBounds(); !end.IsZero() && end.Before(to) { // the clocks change in between
		return `t/1800`, func(k int64) string { return time.Unix(k*1800, 0).In(loc).Format(time.DateOnly) }
	}
	_, off := from.Zone()
	return fmt.Sprintf(`(t+%d)/86400`, off), func(k int64) string { return time.Unix(k*86400, 0).UTC().Format(time.DateOnly) }
}

// What the bars of a chart stand for, as the layout of their names. An hour can come twice when
// the clocks change.
const (
	byDay     = time.DateOnly
	byHour    = "2006-01-02 15 -0700"
	byQuarter = "2006-01-02 15:04 -0700"
)

// dayStart is when a day begins. Where the clocks go forward at midnight, that is an hour later, and
// time.Date may return a time of the day before.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if t.Day() != time.Date(y, m, d, 12, 0, 0, 0, loc).Day() {
		_, t = t.ZoneBounds()
	}
	return t
}

// hourStart is when an hour of a day begins. If the clocks skip it, that is when they do, and if it
// comes twice, the first one counts.
func hourStart(y int, m time.Month, d, h int, loc *time.Location) time.Time {
	t, end := dayStart(y, m, d, loc), dayStart(y, m, d+1, loc)
	for t.Before(end) && t.Hour() < h {
		t = t.Add(15 * time.Minute) // no change of the clocks is in between
	}
	return t
}

// nextDay is when the day after a time begins.
func nextDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return dayStart(y, m, d+1, t.Location())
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
	Factor *float64 `json:"factor,omitempty"` // of a model
	// Parts splits a model by the ids it was recorded under, if there are several, and
	// anything else by account, device and program.
	Parts  []*usageRow `json:"parts,omitempty"`
	Column *column     `json:"column,omitempty"`
	Daily  []*timeRow  `json:"daily,omitempty"` // for the rows that a request names as open

	User    string `json:"user,omitempty"`
	Account string `json:"account,omitempty"`
	Device  string `json:"device,omitempty"`
	App     string `json:"app,omitempty"`
}

// column is one bar of a chart, which stands for some time or for a row. It is divided by the
// dimension that a request asks for.
type column struct {
	Tokens map[string]int64   `json:"tokens"`
	Calls  map[string]int64   `json:"calls"`
	Cost   map[string]float64 `json:"cost"` // weighted
	USD    float64            `json:"usd"`  // in all, at API prices
}

func newColumn() column {
	return column{Tokens: map[string]int64{}, Calls: map[string]int64{}, Cost: map[string]float64{}}
}

// layer is a part that columns have.
type layer struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	Factor *float64 `json:"factor,omitempty"` // of a model
	Slot   int      `json:"slot,omitempty"`   // its colour
	Colour string   `json:"colour,omitempty"` // the one that was chosen instead
}

func (x *column) add(part string, c cell) {
	x.Tokens[part] += c.tokens.Total()
	x.Calls[part] += c.tokens.Calls
	x.Cost[part] += c.weighted()
	x.USD += c.usd
}

// tally sums up usage by one dimension, the rows, and divides the sums by another.
type tally struct {
	split, divide, model *axis

	total    sum
	rows     map[string]*usageRow
	series   map[string]*usageRow // what the rows are divided into
	unpriced map[string]bool      // models
	cycles   map[*cycle]bool      // in which something was used
}

func newTally(split, divide, model *axis) *tally {
	return &tally{split: split, divide: divide, model: model, rows: map[string]*usageRow{}, series: map[string]*usageRow{}, unpriced: map[string]bool{}, cycles: map[*cycle]bool{}}
}

// place returns the row of a dimension that a cell belongs to.
func place(in map[string]*usageRow, a *axis, c cell) *usageRow {
	k := a.key(c)
	if in[k] == nil {
		in[k] = &usageRow{Key: k, Name: a.name(k)}
		if f := c.factor; a.by == "model" {
			in[k].Factor = &f
		}
	}
	return in[k]
}

func (x *tally) add(c cell) *usageRow {
	row := place(x.rows, x.split, c)
	if row.Column == nil {
		b := newColumn()
		row.Column = &b
	}
	row.add(c)
	row.Column.add(place(x.series, x.divide, c).Key, c)
	x.total.add(c)
	x.cycles[c.cycle] = true
	if !c.priced {
		x.unpriced[x.model.name(c.model)] = true
	}
	return row
}

// bySize puts the largest rows first.
func bySize(a, b *usageRow) int {
	return cmp.Or(cmp.Compare(b.Weighted, a.Weighted), cmp.Compare(b.Total(), a.Total()), cmp.Compare(a.Key, b.Key))
}

// answer is what the panel draws.
func (x *tally) answer() map[string]any {
	rows, layers := slices.AppendSeq([]*usageRow{}, maps.Values(x.rows)), []layer{}
	slices.SortFunc(rows, bySize)
	for _, l := range slices.SortedFunc(maps.Values(x.series), bySize) {
		layers = append(layers, layer{l.Key, l.Name, l.Factor, x.divide.colours.slots[l.Key], x.divide.colours.chosen[l.Key]})
	}
	return map[string]any{"by": x.split.by, "stack": x.divide.by, "total": x.total, "rows": rows, "series": layers, "unpriced": inside(x.unpriced)}
}

// inside lists what a set holds, in order.
func inside(set map[string]bool) []string {
	out := slices.AppendSeq([]string{}, maps.Keys(set))
	slices.Sort(out)
	return out
}

// timeRow is the column of a day, or of an hour or a quarter if it says which.
type timeRow struct {
	Day   string `json:"day"`
	Hour  string `json:"hour,omitempty"`
	Later bool   `json:"later,omitempty"` // it has not begun yet
	column
}

// calendar returns the columns of a chart, and a function that adds usage to them. That one
// reports whether the column is there. Days and quarters are left out until they begin, while the
// hours of a day are always complete.
func calendar(from, to, now time.Time, unit string) (rows []*timeRow, add func(bar, part string, c cell) bool) {
	rows = []*timeRow{} // there are none in the future
	index := map[string]*timeRow{}
	for t := from; t.Before(to) && (unit == byHour || !t.After(now)); {
		row := &timeRow{Day: t.Format(time.DateOnly), column: newColumn()}
		index[t.Format(unit)] = row
		switch unit {
		case byDay:
			t = nextDay(t)
		case byHour:
			row.Hour, row.Later = t.Format("15:00"), t.After(now)
			t = t.Add(time.Hour)
		case byQuarter:
			row.Hour = t.Format("15:04")
			t = t.Add(15 * time.Minute)
		}
		rows = append(rows, row)
	}
	return rows, func(bar, part string, c cell) bool {
		row := index[bar]
		if row != nil {
			row.add(part, c)
		}
		return row != nil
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

// usage sums up the calls of some time by one dimension, the rows. The charts show the days, the
// hours of a single day or the rows as columns, and what those are divided by is a second
// dimension. That can be left to the server.
func (s *Server) usage(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	by, stack, dims := cmp.Or(r.FormValue("by"), "model"), cmp.Or(r.FormValue("stack"), "model"), v.dims()
	auto := stack == "auto"
	if !slices.Contains(dims, by) || !auto && !slices.Contains(dims, stack) {
		return errForbidden
	}
	ctx, loc, now := r.Context(), s.location(r.Context()), s.now()
	g, err := s.sight(ctx, v)
	if err != nil {
		return err
	}
	at, err := period(r, v, now.In(loc))
	if err != nil {
		return err
	}
	filters, err := s.filters(ctx, g, dims, at.want, r.Form)
	if err != nil {
		return err
	}
	if at.cycles {
		if err := s.locate(ctx, g, &at, filters, now.In(loc)); err != nil {
			return err
		}
	}
	if auto {
		stack = "model"
		if by == stack && slices.Contains(dims, "account") && filters.several(g, at.want.with(rights{Accounts: true})) {
			stack = "account"
		}
	}
	axes := map[string]*axis{}
	for _, d := range []string{by, stack, "model", "account"} {
		if axes[d], err = s.axis(ctx, g, d, at.want); err != nil {
			return err
		}
	}
	split, sums, partOf := axes[by], newTally(axes[by], axes[stack], axes["model"]), g.parts(by, at.want)
	other := func(c cell) bool { return at.family != "" && at.family != family(c.model) }
	outside := map[string]bool{} // whose usage belongs to no cycle that is known
	count := func(c cell) {
		if at.cycles && c.cycle == nil {
			if !other(c) && filters.wanted(c) {
				outside[axes["account"].name(axes["account"].key(c))] = true
			}
			return
		}
		if !filters.pass(c) || other(c) {
			return
		}
		row, part := sums.add(c), partOf(c)
		i := slices.IndexFunc(row.Parts, func(p *usageRow) bool { return p.Key == part.Key })
		if i < 0 {
			i = len(row.Parts)
			row.Parts = append(row.Parts, &part)
		}
		row.Parts[i].add(c)
	}
	var daily []*timeRow
	var barOf func(int64) string
	var add func(bar, part string, c cell) bool
	open := map[string]func(bar, part string, c cell) bool{} // rows that want a chart, too; made when needed
	for _, k := range r.Form["open"] {
		open[k] = nil
	}
	draw := func(c cell) {
		if at.cycles && c.cycle == nil || !filters.pass(c) || other(c) {
			return
		}
		bar, part := barOf(c.key), place(sums.series, sums.divide, c)
		if !add(bar, part.Key, c) {
			return
		}
		part.add(c)
		k := split.key(c)
		if add, wanted := open[k]; wanted && sums.rows[k] != nil {
			if add == nil {
				sums.rows[k].Daily, add = calendar(at.chart, at.to, now, at.unit)
				open[k] = add
			}
			add(bar, part.Key, c)
		}
	}
	each := func(c cell) { count(c); draw(c) }
	if at.cycles || at.chart.Before(at.from) { // the chart does not show just what counts
		if err := s.cells(ctx, g, at.want, at.from.Unix(), at.to.Unix(), at.within, "0", nil, count); err != nil {
			return err
		}
		each = draw
	}
	if at.cycles {
		at.fit(sums.cycles, now.In(loc))
	}
	expr, name := barKey(at.chart, at.to, at.unit)
	barOf = name
	daily, add = calendar(at.chart, at.to, now, at.unit)
	if err := s.cells(ctx, g, at.want, at.chart.Unix(), at.to.Unix(), at.within, expr, nil, each); err != nil {
		return err
	}
	for _, row := range sums.rows {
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
	names := map[string]string{}
	for _, x := range sums.series {
		names[x.Key] = x.Name
	}
	date := func(t time.Time) string { return t.In(loc).Format(time.DateOnly) }
	end := at.to.Add(-time.Second)
	if at.cycles && at.back == 0 {
		end = now.In(loc)
	}
	out := sums.answer()
	maps.Copy(out, map[string]any{"bar": map[string]string{byDay: "day", byHour: "hour", byQuarter: "quarter"}[at.unit],
		"from": date(at.from), "to": date(end), "hours": [2]int{at.from.Hour(), end.Hour() + 1}, "today": date(now),
		"daily": daily, "choices": filters.choices(), "timezone": loc.String(),
		"models": names}) // pages of 0.2.3 that are still open need these to draw, and only then load the new files
	if at.cycles {
		maps.Copy(out, map[string]any{"cycles": inOrder(sums.cycles, loc), "outside": inside(outside), "back": at.back, "older": at.older, "newer": at.newer,
			"family": at.family, "families": at.families})
	}
	return reply(w, out)
}

const maxDays = 3660

// times says which usage counts, and how charts show it.
type times struct {
	from, to time.Time
	chart    time.Time // where the charts begin
	unit     string    // what their bars stand for
	want     rights    // that it takes

	// Only what was used in one of these cycles counts, if that was asked for.
	cycles       bool
	within       cycles
	window       string   // how long they are
	back         int      // how many of them ago, or 0 for the running ones
	older, newer int      // the same for those next to them, or 0 if there are none
	family       string   // of the models, or empty for all
	families     []string // in which there is something
}

// hourly is how long a chart with a bar for each hour can be.
const hourly = 36 * time.Hour

// fit makes the charts begin with the first cycle in which something was used, and end with the last
// one unless that is running.
func (at *times) fit(used map[*cycle]bool, now time.Time) {
	loc := now.Location()
	first, last := now.Unix(), int64(0)
	for x := range used {
		first, last = min(first, x.start()), max(last, x.end())
	}
	if at.back == 0 || len(used) > 0 {
		at.from = time.Unix(first, 0).In(loc)
	}
	if at.back > 0 && len(used) > 0 {
		at.to = time.Unix(last, 0).In(loc)
	}
	if at.unit == byQuarter {
		at.chart = time.Unix(at.from.Unix()/900*900, 0).In(loc)
		return
	}
	y, m, d := at.from.Date()
	at.chart = dayStart(y, m, d, loc)
	if tomorrow := nextDay(at.chart); now.Before(tomorrow) {
		at.unit, at.to = byHour, tomorrow
	} else if at.to.Sub(at.from) < hourly {
		if at.unit, at.chart = byHour, hourStart(y, m, d, at.from.Hour(), loc); at.back == 0 {
			at.to = now.Add(time.Second)
		}
	}
}

// period reads what to sum up: the last few days, from one hour to another, or the quota windows of
// one length, which are running or were so many before those. The chart starts earlier when there are
// only a few days, because so few columns say little. A day or little more is shown by the hour.
func period(r *http.Request, v *Viewer, now time.Time) (at times, err error) {
	loc := now.Location()
	y, m, d := now.Date()
	midnight := func(day int) time.Time { return dayStart(y, m, day, loc) }
	at.want, at.unit = rights{Usage: true}, byDay
	if window := r.FormValue("cycle"); window != "" {
		at.back, err = strconv.Atoi(cmp.Or(r.FormValue("back"), "0"))
		if window != "5h" && window != "weekly" || err != nil || at.back < 0 || at.back > maxDays/7 || at.back > 0 && window != "weekly" {
			return at, bad("未知的周期")
		}
		at.cycles, at.window, at.family, at.want.Quota = true, window, r.FormValue("family"), true // when a window began tells something about the quota
		if !v.may(at.want) {
			return at, errForbidden
		}
		if window == "5h" {
			at.unit = byQuarter
		}
		return at, nil
	}
	if a, b := r.FormValue("from"), r.FormValue("to"); a != "" || b != "" {
		first, ok := hourOf(a, 0, loc)
		last, fine := hourOf(b, 24, loc)
		if !ok || !fine || !last.After(first) || last.Sub(first) > (maxDays+1)*24*time.Hour {
			return at, bad("日期范围无效")
		}
		at.from, at.to, at.chart = first, last, first
	} else {
		days, _ := strconv.Atoi(r.FormValue("days"))
		if days < 1 || days > maxDays {
			days = 7
		}
		at.from, at.to, at.chart = midnight(d-days+1), midnight(d+1), midnight(d-max(days, 7)+1)
		if days == 1 {
			at.chart = at.from
		}
	}
	if at.to.Sub(at.from) < hourly {
		at.unit = byHour
	}
	return at, nil
}

// hourOf reads an hour of a day, like 2026-12-27T08. That can be 24 as well, and a date alone means
// another given one.
func hourOf(text string, h int, loc *time.Location) (time.Time, bool) {
	date, hour, given := strings.Cut(text, "T")
	day, err := time.Parse(time.DateOnly, date)
	if err == nil && given {
		h, err = strconv.Atoi(hour)
	}
	if err != nil || h < 0 || h > 24 {
		return time.Time{}, false
	}
	return hourStart(day.Year(), day.Month(), day.Day(), h, loc), true
}

// parts returns how a row is split further. Nothing appears there that the viewer may not
// see, or that the row already says. want is what it takes to see the usage at all.
func (g *sight) parts(by string, want rights) func(cell) usageRow {
	mixed := by != "user" && by != "account" && by != "device" && len(g.users(rights{Usage: true})) > 1 // rows with more than one user
	return func(c cell) usageRow {
		if by == "model" {
			return usageRow{Key: c.id}
		}
		p, account, device := usageRow{}, c.who[0], c.who[1]
		if mixed {
			p.User = g.devices[device].owner
		}
		if by != "account" && g.cell(account, device, want.with(rights{Accounts: true})) {
			p.Account = g.accountName(account)
		}
		if by != "device" && g.cell(account, device, want.with(rights{Devices: true})) {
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
	by      string
	key     func(cell) string
	names   map[string]string // of the rows, once key has returned them
	colours colours           // of models
}

func (a *axis) name(key string) string {
	if a.by == "model" && a.names[key] == "" {
		return pretty(key)
	}
	return cmp.Or(a.names[key], key)
}

// axis finds the rows of a dimension. want is what it takes to see the usage at all.
func (s *Server) axis(ctx context.Context, g *sight, by string, want rights) (*axis, error) {
	if by == "model" {
		names, err := s.modelNames(ctx)
		if err != nil {
			return nil, err
		}
		colours, err := s.colours(ctx)
		return &axis{by, func(c cell) string { return c.model }, names, colours}, err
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
	want = want.with(dimensions[slices.IndexFunc(dimensions, func(d dimension) bool { return d.by == by })].want)
	return &axis{by, func(c cell) string {
		account, device, app := c.who[0], c.who[1], c.who[2]
		if !g.cell(account, device, want) {
			return g.userKey(device)
		}
		return id(account, device, app)
	}, names, colours{}}, nil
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
