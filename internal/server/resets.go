package server

import (
	"context"
	"database/sql"
	"slices"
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

const members = `account_id IN (SELECT id FROM accounts WHERE pool_id=(SELECT pool_id FROM accounts WHERE id=?))`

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
		const mine = `account_id IN (SELECT id FROM accounts WHERE pool_id=?)`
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
		_, err := tx.Exec(`DELETE FROM resets WHERE `+mine+` AND at=? AND sure=0 AND doubt=0 OR ends<=?`, p.ID, rises[0].at, s.now().Unix())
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
		if g := p.gauge(bucket); g != nil && abs(g.ResetAt-ends) <= 120 && at-g.RefilledAt > 6*3600 {
			g.RefilledAt = at
			g.gone += 1 - low
		}
	}
	return rows.Err()
}
