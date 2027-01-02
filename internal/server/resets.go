package server

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
)

// Google resets a quota now and then before its window is over, and that goes on as if nothing had
// happened. So only the amount tells. It also grows when a call gives back what was set aside for it,
// and for some seconds when a screen shows what it knew before a rest. Everything that may have been
// a reset is written down first, and decided about when it has lasted for a while.

// rise is that there was suddenly more left of a running window.
type rise struct {
	bucket    string
	ends, at  int64
	low, high float64 // what was left before and after
}

// The accounts of a pool, by one of them and by the pool.
const (
	members = `account_id IN (SELECT id FROM accounts WHERE pool_id=(SELECT pool_id FROM accounts WHERE id=?))`
	mine    = `account_id IN (SELECT id FROM accounts WHERE pool_id=?)`
)

// risen compares a reading of a running window with the one before. When all is left, clients do not say
// when the window ends. In a pool that others use, too, that can as well be about a quota that somebody
// has on their own and never used. So there is a doubt until it comes with the end, or from another
// account.
func (x *snapshot) risen(tx *sql.Tx, bucket string, r, before state, alone bool) error {
	if before.at > x.at {
		return nil // that one came late
	}
	if _, err := tx.Exec(`DELETE FROM resets WHERE `+members+` AND bucket=? AND sure=0 AND low>=?`, x.account, bucket, r.left-.02); err != nil {
		return err // it was not more after all
	}
	doubt := x.account
	if alone || r.reset > 0 {
		doubt = 0
	}
	res, err := tx.Exec(`UPDATE resets SET high=max(high,?), doubt=iif(doubt=?,doubt,0) WHERE `+members+` AND bucket=? AND sure=0`, r.left, doubt, x.account, bucket)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 || r.left-before.left < .02 && (r.left < whole || before.left >= whole) {
		return nil
	}
	_, err = tx.Exec(`INSERT OR IGNORE INTO resets SELECT id,?,?,?,?,?,?,0 FROM accounts WHERE pool_id=(SELECT pool_id FROM accounts WHERE id=?)`,
		bucket, before.reset, x.at, before.left, r.left, doubt, x.account)
	return err
}

// settleResets decides about what was written down. After a reset, everybody has the whole quota
// again: thresholds and limits count from there.
func (s *Server) settleResets(ctx context.Context) error {
	now := s.now().Unix()
	var waiting bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resets WHERE sure=0 AND doubt=0 AND at<=?)`, now-50).Scan(&waiting); err != nil || !waiting {
		return err
	}
	pools, err := s.loadPools(ctx)
	if err != nil {
		return err
	}
	base, err := s.proBase(ctx)
	if err != nil {
		return err
	}
	for _, p := range pools {
		rises, err := s.rises(ctx, p.ID, now-50)
		if err != nil {
			return err
		}
		for len(rises) > 0 {
			n := slices.IndexFunc(rises, func(x rise) bool { return x.at != rises[0].at })
			if n < 0 {
				n = len(rises)
			}
			if err := s.decide(ctx, p, rises[:n], base); err != nil {
				return err
			}
			rises = rises[n:]
		}
	}
	return nil
}

// rises returns what has yet to be decided about a pool, in order of time.
func (s *Server) rises(ctx context.Context, pool, until int64) (out []rise, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT r.bucket,r.ends,r.at,r.low,r.high FROM resets r JOIN accounts a ON a.id=r.account_id
		WHERE a.pool_id=? AND r.sure=0 AND r.doubt=0 AND r.at<=? ORDER BY r.at,r.bucket`, pool, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var x rise
		if err := rows.Scan(&x.bucket, &x.ends, &x.at, &x.low, &x.high); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// decide settles what one answer of agy told about a pool.
func (s *Server) decide(ctx context.Context, p *pool, rises []rise, base map[string]float64) error {
	weeks := map[string]bool{} // the families of which the week was reset
	most := func(x rise) bool { return x.high >= .95 && x.high-x.low > .09 }
	each := func(is func(x rise, g *gauge) bool) {
		for _, x := range rises { // calls can set aside so much of five hours that it tells nothing
			if g := p.gauge(x.bucket); g != nil && g.Window == "weekly" && is(x, g) {
				weeks[g.Family] = true
			}
		}
	}
	each(func(x rise, g *gauge) bool {
		more, worth := x.high-x.low, base[x.bucket]*g.Units
		if worth <= 0 {
			return more >= .4
		}
		return more*worth >= 15 && (more >= .4 || most(x)) // several calls together can set aside less than that
	})
	each(func(x rise, _ *gauge) bool { return len(weeks) > 0 && most(x) }) // then it was hardly by chance
	var sure []rise
	for _, x := range rises {
		g := p.gauge(x.bucket)
		if g == nil {
			continue
		}
		was := weeks[g.Family]
		if !was && x.high >= whole { // whatever is used of a window is missing until the next reset
			used, err := s.usedBefore(ctx, p.ID, g, x)
			if err != nil {
				return err
			}
			was = used
		}
		if was {
			sure = append(sure, x)
		}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, x := range sure {
			res, err := tx.Exec(`UPDATE resets SET sure=1 WHERE `+mine+` AND bucket=? AND at=? AND sure=0`, p.ID, x.bucket, x.at)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue // it was not more after all
			}
			for _, q := range []string{`UPDATE webhook_state SET reset_at=0 WHERE pool_id=? AND bucket=?`, `DELETE FROM limit_state WHERE pool_id=? AND bucket=?`} {
				if _, err := tx.Exec(q, p.ID, x.bucket); err != nil {
					return err
				}
			}
		}
		// What was found out is also of use to the other pools, as long as they have windows of that time.
		now := s.now().Unix()
		_, err := tx.Exec(`DELETE FROM resets WHERE `+mine+` AND at=? AND sure=0 AND doubt=0 OR ends<=iif(sure=0,?,?)`, p.ID, rises[0].at, now, now-week)
		return err
	})
}

// usedBefore reports whether anything is known to have been used of a window, or since the last time
// that it was reset.
func (s *Server) usedBefore(ctx context.Context, pool int64, g *gauge, x rise) (bool, error) {
	from := max(x.ends-bucketLength(x.bucket), g.RefilledAt)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT model FROM usage WHERE t>=? AND t<=? AND account_id IN (SELECT id FROM accounts WHERE pool_id=?)`, from-from%slot, x.at, pool)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	used := false
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return false, err
		}
		used = used || family(s.mainModel(model)) == g.Family
	}
	return used, rows.Err()
}

// refill tells the gauges when Google has reset them last, and what had been used before.
func (s *Server) refill(ctx context.Context, pools map[int64]*pool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT a.pool_id,r.bucket,r.ends,r.at,r.low FROM resets r JOIN accounts a ON a.id=r.account_id WHERE r.sure=1 ORDER BY r.at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ends, at int64
		var bucket string
		var low float64
		if err := rows.Scan(&id, &bucket, &ends, &at, &low); err != nil {
			return err
		}
		p := pools[id]
		if p == nil {
			continue
		}
		// Pools that turned out to be one have each noticed it on their own.
		if g := p.gauge(bucket); g != nil && abs(g.ResetAt-ends) <= 120 && at-g.RefilledAt > together {
			g.RefilledAt = at
			g.gone += 1 - low
		}
	}
	return rows.Err()
}

/* ---------- pools that have not noticed a reset ---------- */

// Google does not reset the quota of a single pool. But it only shows if enough was used before, and little
// between the reset and the next reading. So once one pool has noticed it, administrators are asked about
// the others, except for those whose readings tell that nothing happened.

const together = 6 * 3600 // resets that are not further apart are the same one

// span is when something happened: after one reading, and no later than the next.
type span struct{ from, at int64 }

// near reports whether two of them can have been at the same time, or so much apart.
func (x span) near(y span, apart int64) bool { return x.from <= y.at+apart && y.from <= x.at+apart }

// verdict is what was decided about a pool.
type verdict struct {
	span
	pool   int64
	bucket string
	sure   int // 1 if the quota was reset, -1 if an administrator said that it was not, 0 if it is too early to tell
}

// settles reports whether it answers the question about an event. While something is used, there is often
// something to be decided, which has nothing to do with what happened before.
func (x verdict) settles(e *event) bool {
	if x.sure == 0 {
		return x.near(e.span, 0)
	}
	return x.near(e.span, together)
}

// event is a reset of the quota for one family, and the pools that have noticed it.
type event struct {
	span
	first int64 // when the first of them did
	pools []int64
}

// question is whether the quota of a pool was reset, too.
type question struct {
	Pool    int64    `json:"pool"`
	Name    string   `json:"name"`
	At      int64    `json:"at"`   // from when on usage would count again
	Seen    []string `json:"seen"` // names of the pools that have noticed it
	Windows []asked  `json:"windows"`

	rises []rise
}

type asked struct {
	Family string  `json:"family"`
	Before float64 `json:"before,omitempty"` // what was left, if that is known
	After  float64 `json:"after"`
}

func (s *Server) verdicts(ctx context.Context) (out []verdict, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT a.pool_id,r.bucket,r.sure,r.at,coalesce((SELECT max(l.at) FROM levels l JOIN accounts b ON b.id=l.account_id
		WHERE b.pool_id=a.pool_id AND l.bucket=r.bucket AND l.at<r.at),r.at-86400) FROM resets r JOIN accounts a ON a.id=r.account_id
		WHERE r.bucket LIKE '%' || ? AND (r.sure<>0 OR r.at>?) ORDER BY r.at`, weekly, s.now().Unix()-600)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var x verdict
		if err := rows.Scan(&x.pool, &x.bucket, &x.sure, &x.at, &x.from); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// gather puts together what several pools have noticed of the same reset, by bucket. Google may take some
// hours to get to all of them.
func gather(all []verdict) map[string][]*event {
	out := map[string][]*event{}
	for _, x := range all {
		if x.sure != 1 {
			continue
		}
		var e *event
		if list := out[x.bucket]; len(list) > 0 && x.near(list[len(list)-1].span, together) {
			e = list[len(list)-1]
		} else {
			e = &event{span: x.span, first: x.at}
			out[x.bucket] = append(out[x.bucket], e)
		}
		if x.from < e.first {
			e.from = max(e.from, x.from)
		} else if x.from >= e.at {
			e.at = x.at
		}
		if !slices.Contains(e.pools, x.pool) {
			e.pools = append(e.pools, x.pool)
		}
	}
	return out
}

// overlooked looks for the place where a window may have been reset without anybody noticing: where there
// was suddenly more left, or so little used before that it would not show. It takes a reading from after
// the event to tell.
func (s *Server) overlooked(ctx context.Context, pool int64, g *gauge, e *event) (x rise, ok bool, err error) {
	if g.From == 0 || g.ResetAt == 0 || g.From >= e.at {
		return x, false, nil // the window has begun since
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.remaining,l.at FROM levels l JOIN accounts a ON a.id=l.account_id
		WHERE a.pool_id=? AND l.bucket=? AND abs(l.ends-?)<=120 ORDER BY l.at`, pool, g.Bucket, g.ResetAt)
	if err != nil {
		return x, false, err
	}
	defer rows.Close()
	var all, list []state
	for rows.Next() {
		var r state
		if err := rows.Scan(&r.left, &r.at); err != nil {
			return x, false, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return x, false, err
	}
	for i, r := range all {
		if n := len(list) - 1; n >= 0 && i+1 < len(all) && r.left > list[n].left+.02 && all[i+1].left <= list[n].left+.02 {
			continue // it did not last
		}
		list = append(list, r)
	}
	next := slices.IndexFunc(list, func(r state) bool { return r.at >= e.at })
	if next < 0 {
		return x, false, nil
	}
	if next == 0 { // nobody knows what was left before
		return rise{g.Bucket, g.ResetAt, e.at, 1, list[0].left}, g.From <= e.from, nil
	}
	for i, r := range list[1 : next+1] {
		before := list[i]
		more := r.left - before.left
		if r.at <= e.from || before.left >= whole || abs64(more) < 1e-9 {
			continue // too early, or nothing was used that could have been given back, or it was not
		}
		if (before.left >= .95 || more*4 >= 1-r.left) && (!ok || more > x.high-x.low) {
			x, ok = rise{g.Bucket, g.ResetAt, min(r.at, e.at), before.left, r.left}, true
		}
	}
	return x, ok, nil
}

// unsure lists the pools about which administrators have to be asked.
func (s *Server) unsure(ctx context.Context, v *Viewer) ([]*question, error) {
	out := []*question{}
	known, err := s.verdicts(ctx)
	if err != nil || len(known) == 0 {
		return out, err
	}
	all, err := s.poolsFor(ctx, v, false)
	if err != nil {
		return nil, err
	}
	names, quota := map[int64]string{}, map[int64]int64{}
	for _, p := range all.Pools {
		names[p.ID], quota[p.ID] = p.Name, cmp.Or(p.SameAs, p.ID)
	}
	noticed := gather(known)
	for _, p := range all.Pools {
		if p.SameAs != 0 {
			continue // whether that is another quota at all is asked first
		}
		var here []*question
		for _, g := range p.Gauges {
			for _, e := range noticed[g.Bucket] {
				if slices.ContainsFunc(known, func(x verdict) bool { return quota[x.pool] == p.ID && x.bucket == g.Bucket && x.settles(e) }) {
					continue
				}
				x, ok, err := s.overlooked(ctx, p.ID, g, e)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				i := slices.IndexFunc(here, func(q *question) bool { return abs(q.At-x.at) <= together })
				if i < 0 {
					i, here = len(here), append(here, &question{Pool: p.ID, Name: p.Name, At: x.at})
				}
				q, a := here[i], asked{Family: g.Family, After: x.high}
				if x.low < whole {
					a.Before = x.low
				}
				q.Windows, q.rises = append(q.Windows, a), append(q.rises, x)
				for _, id := range e.pools {
					if name := names[id]; name != "" && !slices.Contains(q.Seen, name) {
						q.Seen = append(q.Seen, name)
					}
				}
				for _, h := range p.Gauges { // its shorter windows go along with the week
					if h.Family == g.Family && h != g {
						if x, ok, err = s.overlooked(ctx, p.ID, h, e); err != nil {
							return nil, err
						} else if ok {
							q.rises = append(q.rises, x)
						}
					}
				}
			}
		}
		out = append(out, here...)
	}
	return out, nil
}

// listResets has the questions for the banner of the panel.
func (s *Server) listResets(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	out, err := s.unsure(r.Context(), v)
	if err != nil {
		return err
	}
	return reply(w, out)
}

// saveReset takes the answer to one of them.
func (s *Server) saveReset(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct {
		Pool, At int64
		Families []string // that it was about, as there may be more by now
		Reset    bool
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	all, err := s.unsure(ctx, v)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(q *question) bool { return q.Pool == in.Pool && abs(q.At-in.At) <= together })
	if i < 0 {
		return errMissing
	}
	sure := -1
	if in.Reset {
		sure = 1
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, x := range all[i].rises {
			if f, _, _ := strings.Cut(x.bucket, "-"); !slices.Contains(in.Families, f) {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM resets WHERE `+mine+` AND bucket=? AND sure=0`, in.Pool, x.bucket); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO resets SELECT id,?,?,?,?,?,0,? FROM accounts WHERE pool_id=?`, x.bucket, x.ends, x.at, x.low, x.high, sure, in.Pool); err != nil {
				return err
			}
			if !in.Reset {
				continue
			}
			// Thresholds that were reached before count again.
			if _, err := tx.Exec(`UPDATE webhook_state SET reset_at=0 WHERE pool_id=? AND bucket=? AND level>=?`, in.Pool, x.bucket, x.low*100); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.hooks.evaluate(ctx, true)
	return done(w)
}
