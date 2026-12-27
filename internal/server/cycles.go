package server

import (
	"cmp"
	"context"
	"database/sql"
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

// cyclesOf finds the running cycles of one length, such as "5h", or those that were so many before
// them. The past is only on record for weeks.
func (s *Server) cyclesOf(ctx context.Context, g *sight, window string, back int) (cycles, error) {
	pools, err := s.loadPools(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.poolNames(ctx, g)
	if err != nil {
		return nil, err
	}
	now := s.now().Unix()
	var h *history
	if back > 0 { // almost a week without any use can lie between two of them
		if h, err = s.history(ctx, g, now-int64(2*back+2)*week); err != nil {
			return nil, err
		}
	}
	out := cycles{}
	for _, p := range pools {
		var members []*account
		for _, a := range g.sorted {
			if a.Pool == p.ID {
				members = append(members, a)
			}
		}
		for _, x := range p.Gauges {
			if x.Window != window {
				continue
			}
			var found []*cycle // the members share them
			for _, a := range members {
				c, known := &cycle{from: x.From, to: x.ResetAt}, x.From > 0
				if back > 0 {
					c, known = weekAgo(back, x.From, now, h.starts(a, members, x.Bucket), h.used[spender{p.ID, x.Family}])
				}
				if !known {
					continue
				}
				if c != nil {
					if i := slices.IndexFunc(found, func(o *cycle) bool { return abs(o.from-c.from) <= 120 }); i >= 0 {
						c = found[i]
					} else {
						c.pool, c.Pool, c.Family = p.ID, names[p.ID], x.Family
						found = append(found, c)
					}
				}
				out[spender{a.ID, x.Family}] = c
			}
		}
	}
	return out, nil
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

// older reports whether anything was used before these cycles, so that it makes sense to go back
// further.
func (s *Server) older(ctx context.Context, g *sight, at times, used map[*cycle]bool) (found bool, err error) {
	before := at.from.Unix()
	for x := range used {
		before = max(before, x.start())
	}
	cond, args := g.where(at.want)
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage WHERE t<? AND `+cond+`)`, append([]any{before}, args...)...).Scan(&found)
	return found, err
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
}

func (s *Server) history(ctx context.Context, g *sight, since int64) (*history, error) {
	h := &history{map[int64]map[string][]known{}, map[spender][]int64{}}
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
	rows, err = s.db.QueryContext(ctx, `SELECT DISTINCT t,account_id,model FROM usage WHERE t>=? ORDER BY t`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t, id int64
		var model string
		if err := rows.Scan(&t, &id, &model); err != nil {
			return nil, err
		}
		if a := g.accounts[id]; a != nil {
			k := spender{a.Pool, family(s.mainModel(model))}
			if u := h.used[k]; len(u) == 0 || u[len(u)-1] != t {
				h.used[k] = append(u, t)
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

// weekAgo finds the week that was so many before the current one, which began then, or 0 if nobody
// knows. Weeks without any use count as well, so that the same number means about the same time for
// all pools; they are nil. It returns false if no week is known at all.
func weekAgo(back int, began, now int64, known, used []int64) (*cycle, bool) {
	next := began
	if began == 0 { // there may have been several since the last one on record
		if len(known) == 0 {
			return nil, false
		}
		next = known[len(known)-1] + week
		if back -= int((now - next) / week); back <= 0 {
			return &cycle{from: next, lost: true}, true
		}
	}
	for n := 0; n < back; {
		from, about, ok := weekBefore(next, known, used)
		if !ok {
			break
		}
		to := min(from+week, next) // some end early
		if n += 1 + int((next-to)/week); n == back {
			return &cycle{About: about, from: from, to: to, next: next}, true
		}
		next = from
	}
	return nil, true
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
