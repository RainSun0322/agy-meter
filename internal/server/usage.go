package server

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"sort"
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

// cell is a sum of calls that share the requested keys, the model and the price.
type cell struct {
	key    int64 // account, or start of a time step, as requested
	who    [3]int64
	model  string
	id     string // under which the model was recorded
	tokens tokens
	rate   rate
	priced bool
}

// byWho is a key for cells that tells accounts, devices and programs apart, in this order.
const byWho = "0,account_id,device_id,app"

// cells sums usage in [from, to). The key is a column expression over the usage table,
// "0" when only models matter. Usage is always split by model and price, so that costs
// add up exactly. A nil accounts slice means all of them.
func (s *Server) cells(ctx context.Context, v *Viewer, from, to int64, key string, accounts []int64) ([]cell, error) {
	if key != byWho {
		key += ",0,0,0"
	}
	epoch, args := "0", []any{}
	bounds := append([]int64{from}, s.prices.changes(from, to)...)
	for _, b := range bounds[1:] {
		epoch += "+(t>=?)"
		args = append(args, b)
	}
	q := `SELECT ` + key + `,model,tier,` + epoch + `,sum(calls),sum(input),sum(cache_read),sum(cache_write),sum(output),sum(thinking) FROM usage WHERE t>=? AND t<?`
	args = append(args, from, to)
	if !v.Admin || v.filter != 0 {
		ids, err := s.visibleDevices(ctx, v)
		if err != nil || len(ids) == 0 {
			return nil, err
		}
		q += ` AND device_id IN (` + marks(len(ids)) + `)`
		for id := range ids {
			args = append(args, id)
		}
	}
	if accounts != nil {
		q += ` AND account_id IN (` + marks(len(accounts)) + `)`
		for _, id := range accounts {
			args = append(args, id)
		}
	}
	rows, err := s.db.QueryContext(ctx, q+` GROUP BY 1,2,3,4,5,6,7`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cell
	for rows.Next() {
		var c cell
		var tier, ep int
		t := &c.tokens
		if err := rows.Scan(&c.key, &c.who[0], &c.who[1], &c.who[2], &c.id, &tier, &ep, &t.Calls, &t.Input, &t.CacheRead, &t.CacheWrite, &t.Output, &t.Thinking); err != nil {
			return nil, err
		}
		c.model = s.mainModel(c.id)
		var p price
		p, c.priced = s.prices.at(c.model, bounds[ep], tier)
		c.rate = p.rate
		out = append(out, c)
	}
	return out, rows.Err()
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

	Account string `json:"account,omitempty"`
	Device  string `json:"device,omitempty"`
	App     string `json:"app,omitempty"`
}

type dayRow struct {
	Day    string           `json:"day"`
	Tokens map[string]int64 `json:"tokens"`
	USD    float64          `json:"usd"`
}

// allowed names the dimensions someone may split usage by. Hiding accounts or devices
// must also hide them here, or the totals would give them away one by one.
func (v *Viewer) allowed(by string) bool {
	switch by {
	case "model", "app":
		return v.Usage
	case "account":
		return v.Usage && v.Accounts
	case "pool":
		return v.Usage && v.Accounts && v.Quota
	case "device":
		return v.Usage && v.Devices
	case "group":
		return v.Admin
	}
	return false
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	by := r.FormValue("by")
	if by == "" {
		by = "model"
	}
	if !v.allowed(by) {
		return errForbidden
	}
	ctx, loc, now := r.Context(), s.location(r.Context()), s.now()
	from, to, chart, err := period(r, now.In(loc))
	if err != nil {
		return err
	}
	keyOf, err := s.keys(ctx, by)
	if err != nil {
		return err
	}
	expr, dayOf := dayKey(chart, to)
	slots, err := s.cells(ctx, v, chart.Unix(), to.Unix(), expr, nil)
	if err != nil {
		return err
	}
	cells := slots
	if by != "model" || chart.Before(from) { // otherwise the chart already has the same calls
		if cells, err = s.cells(ctx, v, from.Unix(), to.Unix(), map[bool]string{true: "0", false: byWho}[by == "model"], nil); err != nil {
			return err
		}
	}
	partOf, err := s.parts(ctx, v, by)
	if err != nil {
		return err
	}
	var total sum
	rows := map[string]*usageRow{}
	models := map[string]bool{}
	missing := map[string]bool{}
	for _, c := range cells {
		k := keyOf(c)
		if rows[k] == nil {
			rows[k] = &usageRow{Key: k}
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
		models[c.model] = true
		if !c.priced {
			missing[c.model] = true
		}
	}
	names, err := s.names(ctx, by)
	if err != nil {
		return err
	}
	modelNames, err := s.names(ctx, "model")
	if err != nil {
		return err
	}
	bySize := func(a, b *usageRow) int {
		if c := cmp.Compare(b.Total(), a.Total()); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	}
	list := make([]*usageRow, 0, len(rows))
	for k, row := range rows {
		if row.Name = names[k]; row.Name == "" {
			if row.Name = k; by == "model" {
				row.Name = pretty(k)
			}
		}
		if len(row.Parts) == 1 && (row.Parts[0].Key == k || row.Parts[0].Key == "") {
			row.Parts = nil // says no more than the row itself
		}
		for _, p := range row.Parts {
			if by == "model" {
				p.Name = label(p.Key, names[p.Key])
			}
		}
		slices.SortFunc(row.Parts, bySize)
		list = append(list, row)
	}
	slices.SortFunc(list, bySize)

	var daily []*dayRow
	index := map[string]*dayRow{}
	for t := chart; t.Before(to) && !t.After(now); t = t.AddDate(0, 0, 1) {
		row := &dayRow{Day: t.Format(time.DateOnly), Tokens: map[string]int64{}}
		index[row.Day] = row
		daily = append(daily, row)
	}
	for _, c := range slots {
		if row := index[dayOf(c.key)]; row != nil {
			row.Tokens[c.model] += c.tokens.Total()
			if c.priced {
				row.USD += c.rate.cost(c.tokens)
			}
			models[c.model] = true
		}
	}
	nameOf := func(m string) string {
		if n := modelNames[m]; n != "" {
			return n
		}
		return pretty(m)
	}
	shown := map[string]string{}
	for m := range models {
		shown[m] = nameOf(m)
	}
	var unpriced []string
	for m := range missing {
		unpriced = append(unpriced, nameOf(m))
	}
	sort.Strings(unpriced)
	first, err := s.firstUse(ctx, v)
	if err != nil {
		return err
	}
	date := func(t time.Time) string { return t.In(loc).Format(time.DateOnly) }
	return reply(w, map[string]any{"by": by, "from": date(from), "to": date(to.Add(-time.Second)), "first": date(first), "today": date(now),
		"total": total, "rows": list, "daily": daily, "models": shown, "unpriced": unpriced, "timezone": loc.String()})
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

// firstUse is when the oldest usage that someone may see was recorded, or now.
func (s *Server) firstUse(ctx context.Context, v *Viewer) (time.Time, error) {
	q, args := `SELECT min(t) FROM usage`, []any{}
	if !v.Admin || v.filter != 0 {
		ids, err := s.visibleDevices(ctx, v)
		if err != nil {
			return time.Time{}, err
		}
		if q += ` WHERE device_id IN (` + marks(len(ids)) + `)`; len(ids) == 0 {
			return s.now(), nil
		}
		for id := range ids {
			args = append(args, id)
		}
	}
	var t sql.NullInt64
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&t); err != nil || !t.Valid {
		return s.now(), err
	}
	return time.Unix(t.Int64, 0), nil
}

// parts returns how a row is split further. Nothing appears there that the viewer may not
// see, or that the row already says.
func (s *Server) parts(ctx context.Context, v *Viewer, by string) (func(cell) usageRow, error) {
	if by == "model" {
		return func(c cell) usageRow { return usageRow{Key: c.id} }, nil
	}
	accounts, devices := map[string]string{}, map[string]string{}
	var err error
	if v.Accounts && by != "account" {
		if accounts, err = s.names(ctx, "account"); err != nil {
			return nil, err
		}
	}
	if v.Devices && by != "device" {
		if devices, err = s.names(ctx, "device"); err != nil {
			return nil, err
		}
	}
	return func(c cell) usageRow {
		p := usageRow{Account: accounts[strconv.FormatInt(c.who[0], 10)], Device: devices[strconv.FormatInt(c.who[1], 10)]}
		if by != "app" {
			p.App = appName(c.who[2])
		}
		if p.Key = strings.Join([]string{p.Account, p.Device, p.App}, "|"); p.Key == "||" {
			p.Key = ""
		}
		return p
	}, nil
}

func appName(code int64) string {
	if code < 0 || code >= int64(len(apps)) {
		code = 0
	}
	return apps[code].name
}

// keys returns how the rows of a dimension are identified. Pools and groups are looked
// up here instead of joining three tables for every row of usage.
func (s *Server) keys(ctx context.Context, by string) (func(cell) string, error) {
	q := map[string]string{"pool": `SELECT id,pool_id FROM accounts`, "group": `SELECT d.id,coalesce(d.group_id,o.group_id) FROM devices d JOIN users o ON o.id=d.user_id`}[by]
	if by == "model" {
		return func(c cell) string { return c.model }, nil
	}
	column := map[string]int{"account": 0, "pool": 0, "device": 1, "group": 1, "app": 2}[by]
	if q == "" {
		return func(c cell) string { return strconv.FormatInt(c.who[column], 10) }, nil
	}
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]int64{acctByKey: acctByKey}
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		m[a] = b
	}
	return func(c cell) string { return strconv.FormatInt(m[c.who[column]], 10) }, rows.Err()
}

// names maps the keys of a dimension to what people call them.
func (s *Server) names(ctx context.Context, by string) (map[string]string, error) {
	if by == "account" {
		as, err := s.accounts(ctx, &Viewer{Admin: true})
		out := map[string]string{"0": "未知账号", "-1": "Gemini API key"}
		for _, a := range as {
			out[strconv.FormatInt(a.ID, 10)] = a.Name
		}
		return out, err
	}
	if by == "app" {
		out := map[string]string{}
		for i, a := range apps {
			out[strconv.Itoa(i)] = a.name
		}
		return out, nil
	}
	q := map[string]string{"model": `SELECT model,name FROM models`, "pool": `SELECT id,name FROM pools`, "device": `SELECT id,name FROM devices`, "group": `SELECT id,name FROM groups`}[by]
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	if by == "pool" {
		out["0"], out["-1"] = "未知账号", "Gemini API key"
	}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		if by == "model" && n == k {
			n = pretty(k)
		}
		out[k] = n
	}
	return out, rows.Err()
}

type account struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Email  string   `json:"email"`
	Alias  string   `json:"alias"`
	Plan   string   `json:"plan"`
	Pool   int64    `json:"pool"`
	Owner  string   `json:"owner"`
	Seen   int64    `json:"seen_at"`
	Device []string `json:"devices"`
	key    string
}

// accounts returns the accounts that were signed in on a visible device.
func (s *Server) accounts(ctx context.Context, v *Viewer) ([]*account, error) {
	cond, args := v.visible()
	rows, err := s.db.QueryContext(ctx, `SELECT a.id,a.email,a.alias,a.plan,a.pool_id,a.seen_at,a.key,o.username,d.name FROM accounts a
	 JOIN device_accounts x ON x.account_id=a.id JOIN devices d ON d.id=x.device_id JOIN users o ON o.id=d.user_id
	 WHERE `+cond+` ORDER BY a.id,d.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*account
	for rows.Next() {
		a, dev := new(account), ""
		if err := rows.Scan(&a.ID, &a.Email, &a.Alias, &a.Plan, &a.Pool, &a.Seen, &a.key, &a.Owner, &dev); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != a.ID {
			out = append(out, a)
		}
		last := out[len(out)-1]
		last.Device = append(last.Device, dev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	same := map[string]int{}
	for _, a := range out {
		same[a.Email]++
	}
	for _, a := range out {
		switch {
		case a.Alias != "":
			a.Name = a.Alias
		case same[a.Email] > 1: // two addresses may look the same once masked
			a.Name = a.Email + " #" + a.key[:min(4, len(a.key))]
		default:
			a.Name = a.Email
		}
	}
	return out, nil
}
