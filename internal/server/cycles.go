package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// cycle is a quota window. Every pool has windows of its own, and separate ones for each family of
// models.
type cycle struct {
	Pool   string `json:"pool"`
	Family string `json:"family"`
	From   string `json:"from"`            // local times, like those of the charts
	To     string `json:"to,omitempty"`    // not known before the next reading
	About  bool   `json:"about,omitempty"` // no reading tells the times; they are worked out from the usage

	pool     int64
	from, to int64
	next     int64 // when the one after it began, or 0 while it is running
	lost     bool  // no cycle at all, but the time since the last one that is known
}

// start is when the first usage slot of the cycle begins.
func (c *cycle) start() int64 { return c.from - c.from%slot }

// end is when the last one ends. A slot in which the next cycle begins belongs to that.
func (c *cycle) end() int64 {
	if c.next == 0 {
		return math.MaxInt64
	}
	return min(c.next-c.next%slot, c.to-c.to%slot+slot)
}

// spender is an account or a pool, with one family of models.
type spender struct {
	id     int64
	family string
}

// cycles has those of all accounts. An account is missing if nothing is known about its windows, and
// has nil if nothing was used at that time.
type cycles map[spender]*cycle

// frame is what an account has of one kind of window: the gauge of its pool, for one family of models.
type frame struct {
	*gauge
	account *account
	pool    *pool
	members []*account // of the pool
	name    string     // of the pool
}

func (f *frame) spender() spender { return spender{f.account.ID, f.Family} }

// start is when the first slot of the running window begins, or 0 if nobody knows.
func (f *frame) start() int64 { return f.From - f.From%slot }

// frames lists them for all accounts and one length of windows, such as "5h".
func (s *Server) frames(ctx context.Context, g *sight, window string) ([]*frame, error) {
	pools, err := s.loadPools(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.poolNames(ctx, g)
	if err != nil {
		return nil, err
	}
	var out []*frame
	for _, p := range pools {
		var members []*account
		for _, a := range g.sorted {
			if a.Pool == p.ID {
				members = append(members, a)
			}
		}
		for _, x := range p.Gauges {
			for _, a := range members {
				if x.Window == window {
					out = append(out, &frame{x, a, p, members, names[p.ID]})
				}
			}
		}
	}
	return out, nil
}

// choose collects the cycle of each frame. It returns false for those that nothing is known about.
// The members of a pool share their cycles.
func choose(all []*frame, of func(*frame) (*cycle, bool)) cycles {
	out, found := cycles{}, map[spender][]*cycle{}
	for _, f := range all {
		c, known := of(f)
		if !known {
			continue
		}
		if k := (spender{f.pool.ID, f.Family}); c != nil {
			if i := slices.IndexFunc(found[k], func(o *cycle) bool { return abs(o.from-c.from) <= 120 }); i >= 0 {
				c = found[k][i]
			} else {
				c.pool, c.Pool, c.Family = f.pool.ID, f.name, f.Family
				found[k] = append(found[k], c)
			}
		}
		out[f.spender()] = c
	}
	return out
}

// running returns the cycle that an account is in.
func (f *frame) running() (*cycle, bool) { return &cycle{from: f.From, to: f.ResetAt}, f.From > 0 }

// locate finds the cycles that a request asks for, and the time that they cover.
func (s *Server) locate(ctx context.Context, g *sight, at *times, f *filters, local time.Time) error {
	all, err := s.frames(ctx, g, at.window)
	if err != nil {
		return err
	}
	now, length := local.Unix(), int64(windowLength(at.window)/time.Second)
	from, to := now-int64(at.back+1)*length-slot, now-int64(at.back)*length+slot // a window can begin within a slot
	if at.back > 0 {
		if from, to, err = s.past(ctx, g, at, f, all, now, from, to); err != nil {
			return err
		}
	} else {
		h, err := s.history(ctx, g, from, nil, func(c cell, _ int64) bool { return g.cell(c.who[0], c.who[1], at.want) && f.wanted(c) })
		if err != nil {
			return err
		}
		at.within = choose(all, (*frame).running)
		at.settle(at.family, all, func(x *frame) int { return after(h.asked[x.spender()], x.start()) })
	}
	at.from, at.to = time.Unix(from, 0).In(local.Location()), time.Unix(to, 0).In(local.Location())
	return nil
}

// past finds weeks before the running ones in which something was used that the filters leave. If
// there is no such week in the place that was asked for, it takes the nearest, first among the older
// ones. Every pool has a week for Gemini and another one for Claude and GPT, which have nothing to
// do with each other. So if it all comes down to one pool, and nothing else was asked for, it is only
// about the family that was used more. The time that they cover stays what it was if there are none.
func (s *Server) past(ctx context.Context, g *sight, at *times, f *filters, all []*frame, now, from, to int64) (int64, int64, error) {
	// Going back so far takes at most twice as many weeks, unless some without any use are among them.
	since := now - int64(2*at.back+5)*week

	// Who is asked for, and whose use tells their weeks.
	last, err := s.lastCalls(ctx)
	if err != nil {
		return 0, 0, err
	}
	by, asked, pools, spots, members := map[spender]*frame{}, map[int64]bool{}, map[int64]bool{}, f.places(), []int64{}
	for _, x := range all {
		by[x.spender()] = x
		for _, device := range x.account.on {
			c := cell{who: [3]int64{x.account.ID, device}}
			if !g.cell(x.account.ID, device, at.want) {
				continue
			}
			if t, known := last[[2]int64{device, x.account.ID}]; known && t < since {
				spots.pass(c) // it can be chosen, although nothing else is known about it yet
			}
			if spots.wanted(c) {
				asked[x.account.ID], pools[x.pool.ID] = true, true
			}
		}
	}
	for _, a := range g.sorted {
		if pools[a.Pool] {
			members = append(members, a.ID)
		}
	}

	var only []int64
	wish := at.family
	for turn := 0; ; turn++ {
		h, err := s.history(ctx, g, since, only, func(c cell, first int64) bool {
			x := by[spender{c.who[0], family(c.model)}]
			return x != nil && (x.From == 0 || first < x.start()) && g.cell(c.who[0], c.who[1], at.want) && f.pass(c)
		})
		if err != nil {
			return 0, 0, err
		}
		found := at.settle(wish, all, func(x *frame) int { return len(h.asked[x.spender()]) - after(h.asked[x.spender()], x.start()) })
		lines, used, oldest := map[*frame]*weeks{}, map[int]bool{}, now
		for _, x := range all {
			if at.family != "" && at.family != x.Family || !pools[x.pool.ID] {
				continue
			}
			w, slots := weeksBefore(x.From, now, since+week, h.starts(x.account, x.members, x.Bucket), h.used[spender{x.pool.ID, x.Family}]), h.asked[x.spender()]
			for i, c := range w.cycles {
				if c.during(slots) {
					used[w.places[i]] = true
				}
			}
			if lines[x] = &w; len(slots) > 0 {
				oldest = min(oldest, slots[0])
			}
		}
		order := slices.Sorted(maps.Keys(used))
		i, _ := slices.BinarySearch(order, at.back)
		if (i+1 >= len(order) || !found) && since > 0 { // go on where they were used before that
			only = members
			next, err := s.lastUse(ctx, since, slices.Collect(maps.Keys(asked)))
			if err != nil {
				return 0, 0, err
			}
			if next > 0 {
				if since = next - 3*week; turn == 3 {
					since = 0 // they are used all the time, but not for what the filters leave
				}
				continue
			}
			if since > oldest-2*week { // the first week is still cut off
				since = oldest - 2*week
				continue
			}
		}
		if i = min(i, len(order)-1); i >= 0 {
			if at.back = order[i]; i > 0 {
				at.newer = order[i-1]
			}
			if i+1 < len(order) {
				at.older = order[i+1]
			}
		}
		at.within = choose(all, func(x *frame) (*cycle, bool) {
			if lines[x] == nil {
				return nil, false
			}
			return lines[x].at(at.back)
		})
		first, end := now, int64(0)
		for x := range lines {
			if c := at.within[x.spender()]; c != nil && !c.lost && c.during(h.asked[x.spender()]) {
				first, end = min(first, c.start()), max(end, c.end())
			}
		}
		if end > 0 {
			from, to = first, end
		}
		return from, to, nil
	}
}

// settle decides which family to show, knowing in how many slots each account used it: the one that
// was asked for, if any. It returns false if there is nothing of that one.
func (at *times) settle(wish string, all []*frame, slots func(*frame) int) bool {
	used, pools := map[string]int{}, map[int64]bool{}
	for _, x := range all {
		if n := slots(x); n > 0 {
			used[x.Family] += n
			pools[x.pool.ID] = true
		}
	}
	at.families, at.family = slices.Sorted(maps.Keys(used)), ""
	if wish == "" || used[wish] > 0 {
		at.family = wish
		return true
	}
	for _, k := range at.families {
		if at.back > 0 && len(pools) == 1 && used[k] >= used[at.family] {
			at.family = k
		}
	}
	return wish == "auto"
}

// lastUse returns when some accounts were used last before some time, or 0.
func (s *Server) lastUse(ctx context.Context, t int64, accounts []int64) (last int64, err error) {
	args := []any{t}
	for _, id := range accounts {
		args = append(args, id)
	}
	err = s.db.QueryRowContext(ctx, `SELECT t FROM usage WHERE t<? AND account_id IN (`+marks(len(accounts))+`) ORDER BY t DESC LIMIT 1`, args...).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return last, err
}

// inOrder sorts cycles and fills in their times.
func inOrder(used map[*cycle]bool, loc *time.Location) []*cycle {
	out := []*cycle{}
	for x := range used {
		if x.From = time.Unix(x.from, 0).In(loc).Format("1/2 15:04"); x.to > 0 {
			x.To = time.Unix(x.to, 0).In(loc).Format("1/2 15:04")
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b *cycle) int {
		return cmp.Or(strings.Compare(a.Pool, b.Pool), cmp.Compare(a.from, b.from), strings.Compare(a.Family, b.Family))
	})
	return out
}

/* ---------- earlier weeks ---------- */

const week = 7 * 86400

// keepWeek notes that an account was seen to have a weekly window with this end.
func keepWeek(tx *sql.Tx, account int64, bucket string, reset, at int64) error {
	res, err := tx.Exec(`UPDATE weeks SET at=max(at,?) WHERE account_id=? AND bucket=? AND abs(reset_at-?)<=120`, at, account, bucket, reset)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err = tx.Exec(`INSERT INTO weeks VALUES(?,?,?,?)`, account, bucket, reset, at)
	}
	return err
}

// known is a week that readings told about.
type known struct {
	from int64
	at   int64 // time of the last reading in it
}

// clashes reports whether two weeks cannot follow each other: they are the same, or both were
// running at a time, so that they belong to different quotas. A week that was over early does not.
func (k known) clashes(o known) bool {
	if k.from > o.from {
		k, o = o, k
	}
	apart := o.from - k.from
	return apart <= 120 || apart < week-120 && k.at > o.from
}

// history is what it takes to tell the weeks of the past.
type history struct {
	known map[int64]map[string][]known // by account and bucket
	used  map[spender][]int64          // the slots in which a pool was used, in order
	asked map[spender][]int64          // those in which an account was, as far as a request asks for it
}

// history reads what these accounts, or all, have used since some time. What is asked for is decided
// once for each origin, by its first use.
func (s *Server) history(ctx context.Context, g *sight, since int64, accounts []int64, wanted func(c cell, first int64) bool) (*history, error) {
	h := &history{map[int64]map[string][]known{}, map[spender][]int64{}, map[spender][]int64{}}
	rows, err := s.db.QueryContext(ctx, `SELECT account_id,bucket,reset_at-?,at FROM weeks`, week)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var bucket string
		var k known
		if err := rows.Scan(&id, &bucket, &k.from, &k.at); err != nil {
			return nil, err
		}
		if h.known[id] == nil {
			h.known[id] = map[string][]known{}
		}
		h.known[id][bucket] = append(h.known[id][bucket], k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	cond, args := ``, []any{since}
	if accounts != nil {
		cond = ` AND account_id IN (` + marks(len(accounts)) + `)`
	}
	for _, id := range accounts {
		args = append(args, id)
	}
	rows, err = s.db.QueryContext(ctx, `SELECT t,account_id,device_id,app,model FROM usage WHERE t>=?`+cond+` ORDER BY t`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	note := func(in map[spender][]int64, k spender, t int64) {
		if u := in[k]; len(u) == 0 || u[len(u)-1] != t {
			in[k] = append(u, t)
		}
	}
	type kind struct {
		family string
		wanted bool
	}
	kinds := map[origin]kind{}
	for rows.Next() {
		var t int64
		var c cell
		if err := rows.Scan(&t, &c.who[0], &c.who[1], &c.who[2], &c.id); err != nil {
			return nil, err
		}
		k, seen := kinds[origin{c.who, c.id}]
		if !seen {
			c.model = s.mainModel(c.id)
			k = kind{family(c.model), g.devices[c.who[1]] != nil && wanted(c, t)}
			kinds[origin{c.who, c.id}] = k
		}
		if a := g.accounts[c.who[0]]; a != nil {
			if note(h.used, spender{a.Pool, k.family}, t); k.wanted {
				note(h.asked, spender{a.ID, k.family}, t)
			}
		}
	}
	return h, rows.Err()
}

// starts returns when the weeks of an account began, as far as that is known. The other members of
// its pool have seen some that it has not. But its own come first, because it may have had another
// quota before it joined them.
func (h *history) starts(a *account, members []*account, bucket string) []int64 {
	all := slices.Clone(h.known[a.ID][bucket])
	for _, m := range members {
		for _, k := range h.known[m.ID][bucket] {
			if !slices.ContainsFunc(all, k.clashes) {
				all = append(all, k)
			}
		}
	}
	out := []int64{}
	for _, k := range all {
		out = append(out, k.from)
	}
	slices.Sort(out)
	return out
}

// weeks are those of an account before the current one, the latest first. The place of each says how
// many weeks before the current one it was. Weeks without any use have a place as well, so that the
// same number means about the same time for all pools.
type weeks struct {
	places []int
	cycles []*cycle
	lost   *cycle // the time since the last week that is known, if nobody knows the current one
	gone   int    // how many weeks that is at least
	known  bool
}

// weeksBefore goes back from the current week, which began then, or 0 if nobody knows, until some
// time.
func weeksBefore(began, now, until int64, known, used []int64) (w weeks) {
	next := began
	if began == 0 { // there may have been several since the last one on record
		if len(known) == 0 {
			return w
		}
		next = known[len(known)-1] + week
		w.lost, w.gone = &cycle{from: next, lost: true}, int((now-next)/week)
	}
	w.known = true
	for n := w.gone; ; {
		from, about, ok := weekBefore(next, known, used)
		if !ok || from < until {
			return w
		}
		to := min(from+week, next) // some end early
		n += 1 + int((next-to)/week)
		w.places, w.cycles = append(w.places, n), append(w.cycles, &cycle{About: about, from: from, to: to, next: next})
		next = from
	}
}

// at returns the week in a place, or nil if nothing was used then. It returns false if no week is
// known at all.
func (w *weeks) at(place int) (*cycle, bool) {
	if w.lost != nil && place <= w.gone {
		return w.lost, true
	}
	if i, ok := slices.BinarySearch(w.places, place); ok {
		return w.cycles[i], true
	}
	return nil, w.known
}

// during reports whether any of these slots lies in a cycle.
func (c *cycle) during(slots []int64) bool {
	i, _ := slices.BinarySearch(slots, c.start())
	return i < len(slots) && slots[i] < c.end()
}

// after counts the slots since some time, or none if that is 0.
func after(slots []int64, t int64) int {
	if t == 0 {
		return 0
	}
	i, _ := slices.BinarySearch(slots, t)
	return len(slots) - i
}

// weekBefore finds the last week that began before next. Where no reading tells about it, such as
// before the first one, it is worked out: a week begins with the first use after the end of the one
// before, so there is no use between its own end and next.
func weekBefore(next int64, known, used []int64) (from int64, about, ok bool) {
	i, _ := slices.BinarySearch(known, next-120)
	j, _ := slices.BinarySearch(used, next-next%slot)
	end := int64(0)
	if i > 0 {
		from = known[i-1]
		if end = from + week; j == 0 || used[j-1] < end || next-end < week {
			return from, false, true
		}
	} else if j == 0 {
		return 0, false, false
	}
	k, _ := slices.BinarySearch(used, max(used[j-1]-week+slot, end))
	return min(used[k], next-next%slot-week), true, true
}
