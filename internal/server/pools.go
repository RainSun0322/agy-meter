package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Plans and what they are worth, with one Google AI Pro plan as the unit. Google
// states that Ultra has 5 or 20 times the Antigravity limits of Pro. There is no
// official ratio for the free plan, so it is shown but not added up.
var planUnits = map[string]float64{"pro": 1, "ultra5": 5, "ultra20": 20, "free": 0, "": 0}

// otherPlans are those whose worth can be changed. Pro is the unit.
var otherPlans = []string{"free", "ultra5", "ultra20"}

// multiples has what administrators say instead, by plan and bucket: the quota for some models may
// grow less with the plan than that for others.
type multiples map[string]map[string]float64

func (m multiples) of(plan, bucket string) float64 {
	if x, ok := m[plan][bucket]; ok {
		return x
	}
	return planUnits[plan]
}

func (s *Server) multiples(ctx context.Context) (multiples, error) {
	m := multiples{}
	return m, setting(ctx, s.db, "plan_units", &m)
}

func guessPlan(text string) string {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "starter") || strings.Contains(t, "free"):
		return "free"
	case strings.Contains(t, "ultra") && strings.Contains(t, "20"):
		return "ultra20"
	case strings.Contains(t, "ultra") && strings.Contains(t, "5"):
		return "ultra5"
	case strings.Contains(t, "ultra"):
		return "" // which of the two has to be chosen by hand
	case strings.Contains(t, "pro"):
		return "pro"
	}
	return ""
}

func windowLength(name string) time.Duration {
	switch name {
	case "weekly", "7d":
		return 7 * 24 * time.Hour
	case "daily":
		return 24 * time.Hour
	}
	d, _ := time.ParseDuration(name)
	return d
}

type gauge struct {
	Bucket    string  `json:"bucket"`
	Family    string  `json:"family"`
	Window    string  `json:"window"`
	Remaining float64 `json:"remaining"`
	ResetAt   int64   `json:"reset_at"` // 0 while the window has not started
	At        int64   `json:"at"`
	Device    string  `json:"device,omitempty"`
	// Assumed is set when the reset time has passed without a new reading.
	Assumed bool `json:"assumed,omitempty"`
	// From is when the running window began. Without a reading since, it is when the last one ended
	// or none had begun. It is missing if there may have been others in the meantime. Members and
	// OtherUSD cover the time since then, or since Google has reset the quota in between. What covers
	// all of the window is only there in that case.
	From       int64 `json:"from,omitempty"`
	RefilledAt int64 `json:"refilled_at,omitempty"`

	Units       float64  `json:"units,omitempty"` // how many Pro plans it is worth, if that is known
	CapacityUSD float64  `json:"capacity_usd,omitempty"`
	Members     []member `json:"members,omitempty"`
	OtherUSD    float64  `json:"other_usd"` // used, but by nobody listed in Members
	OtherAllUSD float64  `json:"other_all_usd,omitempty"`

	account, device int64
	gone            float64 // the share that was used before the quota was reset in between
}

// member is an account, or a user where the accounts may not be named.
type member struct {
	Key   string  `json:"key"`
	Name  string  `json:"name"`
	USD   float64 `json:"usd"`
	Share float64 `json:"share,omitempty"` // of the pool's capacity, when known
	All   float64 `json:"all_usd,omitempty"`
}

// person is what a member is apart from the windows.
type person struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Last  int64  `json:"last,omitempty"`  // time of the latest call
	User  int64  `json:"user,omitempty"`  // whose account it is, unless that is somebody else and the viewer no administrator
	Owner string `json:"owner,omitempty"` // name of the user, for administrators
}

type pool struct {
	ID       int64         `json:"id"`
	Name     string        `json:"name"`
	Plan     string        `json:"plan"`
	Units    float64       `json:"units"` // unless something else was set for a bucket
	Shared   bool          `json:"shared"`
	Gauges   []*gauge      `json:"gauges"`
	People   []*person     `json:"people,omitempty"` // whose usage may be seen
	Accounts []poolAccount `json:"accounts,omitempty"`
	SameAs   int64         `json:"same_as,omitempty"` // seems to be the same quota as this pool
	Odd      []poolAccount `json:"odd,omitempty"`     // members whose readings do not fit the others

	members int
	raw     map[int64]map[string]*gauge // by account, as reported
}

// poolAccount is deliberately small: the full account names its owner and devices,
// which the viewer may not be allowed to see.
type poolAccount struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// since is from when on usage counts for what is left.
func (g *gauge) since() int64 { return max(g.From, g.RefilledAt) }

func (p *pool) gauge(bucket string) *gauge {
	for _, g := range p.Gauges {
		if g.Bucket == bucket {
			return g
		}
	}
	return nil
}

// counts reports whether a pool has a part in the totals.
func (p *pool) counts() bool {
	return len(p.Gauges) == 0 && p.Units > 0 || slices.ContainsFunc(p.Gauges, func(g *gauge) bool { return g.Units > 0 })
}

// sameQuota compares the gauges of two accounts: 1 when they show one shared quota,
// -1 when they cannot, 0 when there is not enough to tell. Windows start at the first
// use, so equal reset times in two windows do not happen by chance.
func sameQuota(a, b map[string]*gauge, now int64) int {
	equal, exact := 0, false
	for id, x := range a {
		y := b[id]
		if y == nil || x.ResetAt <= now || y.ResetAt <= now || max(x.Remaining, y.Remaining) >= whole {
			continue // a window that is over or has not started says nothing
		}
		if abs(x.ResetAt-y.ResetAt) > 120 {
			return -1
		}
		equal++
		exact = exact || abs64(x.Remaining-y.Remaining) < 1e-6
	}
	if equal >= 2 || (equal == 1 && exact) {
		return 1
	}
	return 0
}

func abs(x int64) int64 { return max(x, -x) }

func abs64(x float64) float64 { return max(x, -x) }

// loadPools returns all pools with their current gauges, whoever may see them.
func (s *Server) loadPools(ctx context.Context) ([]*pool, error) {
	now := s.now().Unix()
	set, err := s.multiples(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p.id,p.name,p.plan,p.units,(SELECT count(*) FROM accounts WHERE pool_id=p.id) FROM pools p ORDER BY p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []*pool
	index := map[int64]*pool{}
	for rows.Next() {
		p := &pool{Gauges: []*gauge{}, raw: map[int64]map[string]*gauge{}} // some never had a reading
		if err := rows.Scan(&p.ID, &p.Name, &p.Plan, &p.Units, &p.members); err != nil {
			return nil, err
		}
		if p.Plan != "custom" {
			p.Units = planUnits[p.Plan]
		}
		if p.members > 0 {
			p.Shared = p.members > 1
			all, index[p.ID] = append(all, p), p
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT a.pool_id,q.account_id,q.bucket,coalesce(b.win,''),q.remaining,q.reset_at,q.at,coalesce(d.name,''),coalesce(d.id,0)
		FROM quota q JOIN accounts a ON a.id=q.account_id LEFT JOIN buckets b ON b.bucket=q.bucket LEFT JOIN devices d ON d.id=q.device_id ORDER BY q.at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		g := new(gauge)
		if err := rows.Scan(&id, &g.account, &g.Bucket, &g.Window, &g.Remaining, &g.ResetAt, &g.At, &g.Device, &g.device); err != nil {
			return nil, err
		}
		p := index[id]
		if p == nil {
			continue
		}
		g.Family, _, _ = strings.Cut(g.Bucket, "-")
		if g.Window == "" {
			_, g.Window, _ = strings.Cut(g.Bucket, "-")
		}
		if g.Units = p.Units; p.Plan != "custom" {
			g.Units = set.of(p.Plan, g.Bucket)
		}
		if p.raw[g.account] == nil {
			p.raw[g.account] = map[string]*gauge{}
		}
		p.raw[g.account][g.Bucket] = g
		// All members read the same gauge, so the latest reading is the pool's: readings
		// are never added up. They arrive in order of time.
		shown, length := *g, int64(windowLength(g.Window)/time.Second)
		switch {
		case g.ResetAt > now:
			shown.From = g.ResetAt - length
		case g.ResetAt > 0:
			shown.Remaining, shown.ResetAt, shown.Assumed, shown.From = 1, 0, true, g.ResetAt
		case g.Remaining >= 1: // it had not started
			shown.From = g.At
		}
		// A window begins with the first use. So whatever is used after one has ended belongs to
		// the next, for as long as that must last.
		if now >= shown.From+length {
			shown.From = 0
		}
		if old := p.gauge(g.Bucket); old != nil {
			*old = shown
		} else {
			p.Gauges = append(p.Gauges, &shown)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range all {
		sort.Slice(p.Gauges, func(i, j int) bool { return gaugeOrder(p.Gauges[i]) < gaugeOrder(p.Gauges[j]) })
	}
	if err := s.refill(ctx, index); err != nil {
		return nil, err
	}
	return all, s.compare(ctx, all, now)
}

func gaugeOrder(g *gauge) string {
	f := map[string]string{"gemini": "0", "3p": "1"}[g.Family]
	if f == "" {
		f = "2" + g.Family
	}
	return f + strconv.FormatInt(int64(windowLength(g.Window)/time.Hour)+10000, 10) + g.Bucket
}

// compare marks pools that seem to be one quota, and members that do not belong.
func (s *Server) compare(ctx context.Context, all []*pool, now int64) error {
	rows, err := s.db.QueryContext(ctx, `SELECT a,b FROM pool_pairs`)
	if err != nil {
		return err
	}
	defer rows.Close()
	apart := map[[2]int64]bool{} // pairs an administrator called independent
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		apart[[2]int64{a, b}] = true
	}
	latest := func(p *pool) map[string]*gauge {
		m := map[string]*gauge{}
		for _, g := range p.Gauges {
			m[g.Bucket] = g
		}
		return m
	}
	index := map[int64]*pool{}
	for _, p := range all {
		index[p.ID] = p
	}
	strange, err := s.strangers(ctx, index, now)
	if err != nil {
		return err
	}
	for i, p := range all {
		for _, q := range all[:i] {
			if q.SameAs == 0 && !apart[[2]int64{q.ID, p.ID}] && sameQuota(latest(p), latest(q), now) > 0 {
				p.SameAs = q.ID
				break
			}
		}
		if !p.Shared {
			continue
		}
		if len(strange[p.ID]) > 0 {
			for _, id := range strange[p.ID] {
				p.Odd = append(p.Odd, poolAccount{ID: id})
			}
			continue
		}
		for id, m := range p.raw {
			votes := 0
			for other, n := range p.raw {
				if other != id {
					votes += sameQuota(m, n, now)
				}
			}
			if votes < 0 && len(p.raw) > 1 {
				p.Odd = append(p.Odd, poolAccount{ID: id})
			}
		}
		sort.Slice(p.Odd, func(i, j int) bool { return p.Odd[i].ID < p.Odd[j].ID })
	}
	return rows.Err()
}

type total struct {
	Bucket  string  `json:"bucket"`
	Family  string  `json:"family"`
	Window  string  `json:"window"`
	Have    float64 `json:"have"` // in Pro units
	Units   float64 `json:"units"`
	HaveUSD float64 `json:"have_usd,omitempty"`
	USD     float64 `json:"usd,omitempty"`
}

type poolView struct {
	Totals  []*total           `json:"totals"`
	Counted int                `json:"counted"`           // pools in the totals
	NoPlan  int                `json:"no_plan,omitempty"` // left out because their plan is unknown
	Free    int                `json:"free,omitempty"`    // left out because there is no official ratio
	Pending int                `json:"pending,omitempty"` // left out until confirmed
	Base    map[string]float64 `json:"base"`              // US dollars of one Pro plan, by bucket
	Pools   []*pool            `json:"pools"`
	Limits  []*limited         `json:"limits,omitempty"`
}

// poolsFor builds what one viewer may see, with who used how much if breakdown is set.
// Accounts outside their view are neither named nor counted; what they used only shows up as
// "other".
func (s *Server) poolsFor(ctx context.Context, v *Viewer, breakdown bool) (*poolView, error) {
	all, err := s.loadPools(ctx)
	if err != nil {
		return nil, err
	}
	chosen, err := s.sight(ctx, v)
	if err != nil {
		return nil, err
	}
	g := chosen.whole() // narrowing the view picks pools, but does not hide who else uses them
	out := &poolView{Base: map[string]float64{}, Pools: []*pool{}, Totals: []*total{}}
	if out.Base, err = s.proBase(ctx); err != nil {
		return nil, err
	}
	names, err := s.poolNames(ctx, g)
	if err != nil {
		return nil, err
	}
	members := map[int64][]*account{}
	visible := map[int64]bool{}
	for _, a := range g.sorted {
		members[a.Pool] = append(members[a.Pool], a)
		visible[a.Pool] = visible[a.Pool] || chosen.account(a.ID, rights{Quota: true})
	}
	quota := func(p *pool) int64 { // it seems to be the same for several pools until an administrator has decided
		if v.Admin && p.SameAs != 0 {
			return p.SameAs
		}
		return p.ID
	}
	users := map[int64][]*account{} // of each quota
	for _, p := range all {
		users[quota(p)] = append(users[quota(p)], members[p.ID]...)
	}
	last := lastCalls{}
	if breakdown {
		if last, err = s.lastCalls(ctx); err != nil {
			return nil, err
		}
		if out.Limits, err = s.limits(ctx, g, slices.DeleteFunc(slices.Clone(all), func(p *pool) bool { return !visible[p.ID] })); err != nil {
			return nil, err
		}
	}
	totals := map[string]*total{}
	for _, p := range all {
		if !visible[p.ID] {
			continue
		}
		p.Name = names[p.ID]
		if breakdown {
			if err := s.shares(ctx, g, p, out.Base, users[quota(p)], last); err != nil {
				return nil, err
			}
		}
		if !visible[p.SameAs] || !v.Admin {
			p.SameAs = 0 // only administrators can act on it
		}
		odd := p.Odd
		p.Odd = nil
		for _, x := range odd {
			if a := g.accounts[x.ID]; v.Admin && a != nil && chosen.account(a.ID, rights{Accounts: true}) {
				p.Odd = append(p.Odd, poolAccount{a.ID, a.Name})
			}
		}
		for _, a := range members[p.ID] {
			if g.account(a.ID, rights{Quota: true, Accounts: true}) {
				p.Accounts = append(p.Accounts, poolAccount{a.ID, a.Name})
			}
		}
		for _, x := range p.Gauges {
			if !g.device(x.device, rights{Devices: true}) { // it may be another member's
				x.Device = ""
			}
		}
		out.Pools = append(out.Pools, p)
		switch {
		case p.SameAs != 0:
			out.Pending++
			continue
		case !p.counts() && p.Plan == "free":
			out.Free++
			continue
		case !p.counts():
			out.NoPlan++
			continue
		}
		out.Counted++
		for _, x := range p.Gauges {
			if x.Units <= 0 {
				continue
			}
			t := totals[x.Bucket]
			if t == nil {
				t = &total{Bucket: x.Bucket, Family: x.Family, Window: x.Window}
				totals[x.Bucket] = t
				out.Totals = append(out.Totals, t)
			}
			t.Units += x.Units
			t.Have += x.Units * x.Remaining
			t.USD += x.Units * out.Base[x.Bucket]
			t.HaveUSD += x.Units * out.Base[x.Bucket] * x.Remaining
		}
	}
	sort.Slice(out.Totals, func(i, j int) bool {
		a, b := out.Totals[i], out.Totals[j]
		return gaugeOrder(&gauge{Family: a.Family, Window: a.Window, Bucket: a.Bucket}) < gaugeOrder(&gauge{Family: b.Family, Window: b.Window, Bucket: b.Bucket})
	})
	return out, nil
}

// defaultBase is what one Pro plan is worth until an administrator says otherwise.
var defaultBase = map[string]float64{"gemini-weekly": 120}

func (s *Server) proBase(ctx context.Context) (map[string]float64, error) {
	var base map[string]float64
	if err := setting(ctx, s.db, "pro_base", &base); err != nil {
		return nil, err
	}
	if base == nil { // never saved; an empty map means that nothing is wanted
		base = maps.Clone(defaultBase)
	}
	return base, nil
}

// factors says for some models how many times its price a call takes from the quota.
type factors map[string]float64

func (f factors) of(model string) float64 {
	if x, ok := f[model]; ok {
		return x
	}
	return 1
}

func (s *Server) factors(ctx context.Context) (factors, error) {
	f := factors{}
	return f, setting(ctx, s.db, "quota_factor", &f)
}

// shares works out who used how much of each running window. agy deducts quota in
// proportion to the cost of the tokens, so usage is compared in US dollars. It takes both to
// see somebody here: the right to see their usage, and that to see their quota. Accounts of other
// pools that seem to have the same quota are not listed, but what they used is not missing either.
func (s *Server) shares(ctx context.Context, g *sight, p *pool, base map[string]float64, accounts []*account, last lastCalls) error {
	seen, named := rights{Usage: true, Quota: true}, rights{Usage: true, Quota: true, Accounts: true}
	var ids []int64
	who := func(account, device int64) (key, name string) {
		if g.cell(account, device, named) {
			return strconv.FormatInt(account, 10), g.accountName(account)
		}
		return g.userKey(device), g.devices[device].owner
	}
	present := map[string]*person{} // everyone who may be seen, even if they used nothing
	for _, a := range accounts {
		for _, device := range a.on {
			if !g.cell(a.ID, device, seen) {
				continue
			}
			ids = append(ids, a.ID)
			if a.Pool != p.ID {
				continue
			}
			k, name := who(a.ID, device)
			q := present[k]
			if q == nil {
				q = &person{Key: k, Name: name}
				if g.admin {
					q.User, q.Owner = a.user, a.Owner
				} else if a.user == g.me {
					q.User = a.user
				}
				present[k], p.People = q, append(p.People, q)
			}
			q.Last = max(q.Last, last[[2]int64{device, a.ID}])
		}
	}
	if len(present) == 0 {
		return nil
	}
	for _, x := range p.Gauges {
		x.CapacityUSD = base[x.Bucket] * x.Units
		used := x.CapacityUSD * (1 - x.Remaining)
		if x.From == 0 {
			continue
		}
		spent, before := map[string]float64{}, map[string]float64{} // the reset, if there was one
		sum, sumBefore := 0.0, 0.0
		err := s.cells(ctx, g, seen, x.From-x.From%slot, s.now().Unix()+slot, nil, fmt.Sprintf("t<%d", x.since()-x.since()%slot), ids, func(c cell) {
			if family(c.model) != x.Family {
				return
			}
			to, all := spent, &sum
			if c.key == 1 {
				to, all = before, &sumBefore
			}
			if *all += c.weighted(); g.accounts[c.who[0]].Pool == p.ID {
				k, _ := who(c.who[0], c.who[1])
				to[k] += c.weighted()
			}
		})
		if err != nil {
			return err
		}
		x.OtherUSD = max(0, used-sum)
		if x.RefilledAt > 0 {
			x.OtherAllUSD = x.OtherUSD + max(0, x.CapacityUSD*x.gone-sumBefore)
		}
		for k, q := range present {
			m := member{Key: k, Name: q.Name, USD: spent[k]}
			if x.RefilledAt > 0 {
				m.All = spent[k] + before[k]
			}
			if x.CapacityUSD > 0 {
				m.Share = m.USD / x.CapacityUSD
			}
			x.Members = append(x.Members, m)
		}
		slices.SortFunc(x.Members, func(a, b member) int {
			return cmp.Or(cmp.Compare(b.USD, a.USD), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Key, b.Key))
		})
	}
	return nil
}

// lastCalls has the time of the latest call by device and account.
type lastCalls map[[2]int64]int64

func (s *Server) lastCalls(ctx context.Context) (lastCalls, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT device_id,account_id,at FROM last_call`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := lastCalls{}
	for rows.Next() {
		var k [2]int64
		var at int64
		if err := rows.Scan(&k[0], &k[1], &at); err != nil {
			return nil, err
		}
		out[k] = at
	}
	return out, rows.Err()
}

func (s *Server) pools(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if !v.may(rights{Quota: true}) {
		return errForbidden
	}
	out, err := s.poolsFor(r.Context(), v, true)
	if err != nil {
		return err
	}
	return reply(w, out)
}

type estimate struct {
	Bucket string  `json:"bucket"`
	USD    float64 `json:"usd"`
	Pool   string  `json:"pool"`
	Used   float64 `json:"used"`  // share of the window that is gone
	Spent  float64 `json:"spent"` // US dollars counted in it
}

// estimates suggests the worth of one Pro plan from what was spent against how far
// the gauge moved. Usage on devices that do not report makes the result too low, so
// the highest one is the best guess.
func (s *Server) estimates(ctx context.Context) (map[string]estimate, error) {
	all, err := s.loadPools(ctx)
	if err != nil {
		return nil, err
	}
	g, err := s.sight(ctx, &Viewer{Admin: true, Scopes: scopes{All: everything}})
	if err != nil {
		return nil, err
	}
	out := map[string]estimate{}
	for _, p := range all {
		var members []*account
		for _, a := range g.sorted {
			if a.Pool == p.ID {
				members = append(members, a)
			}
		}
		if !p.counts() || p.SameAs != 0 || len(members) == 0 {
			continue
		}
		if err := s.shares(ctx, g, p, nil, members, nil); err != nil {
			return nil, err
		}
		for _, x := range p.Gauges {
			e := estimate{Bucket: x.Bucket, Pool: p.Name, Used: 1 - x.Remaining}
			for _, m := range x.Members {
				e.Spent += m.USD
			}
			if e.Used < .05 || e.Spent == 0 || x.Units <= 0 { // too little to divide by
				continue
			}
			if e.USD = e.Spent / e.Used / x.Units; e.USD > out[x.Bucket].USD {
				out[x.Bucket] = e
			}
		}
	}
	return out, nil
}

// removeEmptyPools drops pools that lost their last account, and limits of users who have none
// left in a pool.
func removeEmptyPools(q *sql.Tx) error {
	for _, table := range []string{"limits", "limit_state"} {
		if _, err := q.Exec(`DELETE FROM ` + table + ` WHERE (pool_id,user_id) NOT IN (SELECT pool_id,user_id FROM accounts)`); err != nil {
			return err
		}
	}
	_, err := q.Exec(`DELETE FROM pools WHERE id NOT IN (SELECT pool_id FROM accounts)`)
	return err
}

// renamePools gives pools that are named after an account which is about to leave them the name of
// one that stays.
func renamePools(tx *sql.Tx, leaving string, args ...any) error {
	_, err := tx.Exec(`WITH gone AS (SELECT id,pool_id,email,alias FROM accounts WHERE `+leaving+`)
		UPDATE pools SET name=(SELECT iif(alias<>'',alias,email) FROM accounts WHERE pool_id=pools.id AND id NOT IN (SELECT id FROM gone) ORDER BY id LIMIT 1)
		WHERE EXISTS(SELECT 1 FROM gone WHERE pool_id=pools.id AND pools.name IN (email,alias))
		AND EXISTS(SELECT 1 FROM accounts WHERE pool_id=pools.id AND id NOT IN (SELECT id FROM gone))`, args...)
	return err
}

// mergePools moves every account of one pool into another.
func (s *Server) mergePools(ctx context.Context, from, into int64) error {
	if from == into {
		return bad("不能合并到自己")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var plan string
		var units float64
		err := tx.QueryRow(`SELECT plan,units FROM pools WHERE id=?`, from).Scan(&plan, &units)
		if errors.Is(err, sql.ErrNoRows) {
			return errMissing
		}
		if err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE accounts SET pool_id=? WHERE pool_id=? AND EXISTS(SELECT 1 FROM pools WHERE id=?)`, into, from, into)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errMissing
		}
		if _, err := tx.Exec(`UPDATE pools SET plan=?,units=? WHERE id=? AND plan=''`, plan, units, into); err != nil {
			return err
		}
		return settle(tx, from, into, false)
	})
}
