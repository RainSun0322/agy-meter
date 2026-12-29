package server

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
)

// limited is somebody who may only take a part of the weekly quota of a pool, with all accounts
// they have in it, and how far they are.
type limited struct {
	Pool      int64   `json:"pool"`
	PoolName  string  `json:"pool_name"`
	User      int64   `json:"user"`
	Name      string  `json:"name"`
	Bucket    string  `json:"bucket"`
	Family    string  `json:"family"`
	Window    string  `json:"window"`
	Limit     float64 `json:"limit"` // percent of the whole quota
	Used      float64 `json:"used"`  // share of it
	Over      bool    `json:"over,omitempty"`
	From      int64   `json:"from"`     // when the week began
	ResetAt   int64   `json:"reset_at"` // 0 before the first reading of a new week
	Remaining float64 `json:"remaining"`

	RefilledAt int64 `json:"refilled_at,omitempty"` // when Google has reset the quota in between, from when on it counts

	known bool // what was used: it takes a plan, a baseline and a week that is running
}

// limits returns whose limits somebody may know, with what was used of them. Administrators know
// them all, and everyone else only their own, if they may see all of their usage and quota in the
// pool.
func (s *Server) limits(ctx context.Context, g *sight, pools []*pool) ([]*limited, error) {
	out := []*limited{}
	rows, err := s.db.QueryContext(ctx, `SELECT l.pool_id,l.user_id,u.username,l.bucket,l.percent FROM limits l JOIN users u ON u.id=l.user_id ORDER BY 1,2,4`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := rights{Usage: true, Quota: true}
	for rows.Next() {
		l := new(limited)
		if err := rows.Scan(&l.Pool, &l.User, &l.Name, &l.Bucket, &l.Limit); err != nil {
			return nil, err
		}
		hidden := func(a *account) bool {
			return a.Pool == l.Pool && a.user == l.User && slices.ContainsFunc(a.on, func(device int64) bool { return !g.cell(a.ID, device, seen) })
		}
		if (g.admin || l.User == g.me) && !slices.ContainsFunc(g.sorted, hidden) {
			out = append(out, l)
		}
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	names, err := s.poolNames(ctx, g)
	if err != nil {
		return nil, err
	}
	base, err := s.proBase(ctx)
	if err != nil {
		return nil, err
	}
	known := []*limited{}
	for _, p := range pools {
		for _, x := range p.Gauges {
			var here []*limited
			for _, l := range out {
				if l.Pool == p.ID && l.Bucket == x.Bucket {
					l.PoolName, l.Family, l.Window, l.From, l.RefilledAt, l.ResetAt, l.Remaining = names[p.ID], x.Family, x.Window, x.From, x.RefilledAt, x.ResetAt, x.Remaining
					here = append(here, l)
				}
			}
			worth := base[x.Bucket] * x.Units
			if known = append(known, here...); len(here) == 0 || worth <= 0 || x.From == 0 {
				continue
			}
			var ids []int64
			for _, a := range g.sorted {
				if a.Pool == p.ID && slices.ContainsFunc(here, func(l *limited) bool { return l.User == a.user }) {
					ids = append(ids, a.ID)
				}
			}
			spent := map[int64]float64{} // by user
			err := s.cells(ctx, g, seen, x.since()-x.since()%slot, s.now().Unix()+slot, nil, "0", ids, func(c cell) {
				if family(c.model) == x.Family {
					spent[g.devices[c.who[1]].user] += c.weighted()
				}
			})
			if err != nil {
				return nil, err
			}
			for _, l := range here {
				l.known, l.Used = true, spent[l.User]/worth
				l.Over = l.Used*100 > l.Limit+1e-9
			}
		}
	}
	return known, nil
}

// limitsOf returns the limits that somebody may know, whatever their view is narrowed to.
func (s *Server) limitsOf(ctx context.Context, v *Viewer) ([]*limited, error) {
	var any bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM limits)`).Scan(&any); err != nil || !any {
		return []*limited{}, err
	}
	g, err := s.sight(ctx, v)
	if err != nil {
		return nil, err
	}
	pools, err := s.loadPools(ctx)
	if err != nil {
		return nil, err
	}
	return s.limits(ctx, g.whole(), pools)
}

// alerts lists the limits that are exceeded, for the banner of the panel.
func (s *Server) alerts(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	all, err := s.limitsOf(r.Context(), v)
	if err != nil {
		return err
	}
	return reply(w, slices.DeleteFunc(all, func(l *limited) bool { return !l.Over }))
}

// setLimits changes limits on the quota of a pool, by user and bucket. Without a value there is
// none any more.
func setLimits(tx *sql.Tx, pool int64, limits map[int64]map[string]*float64) error {
	for user, buckets := range limits {
		for bucket, percent := range buckets {
			if percent == nil {
				for _, table := range []string{"limits", "limit_state"} {
					if _, err := tx.Exec(`DELETE FROM `+table+` WHERE pool_id=? AND user_id=? AND bucket=?`, pool, user, bucket); err != nil {
						return err
					}
				}
				continue
			}
			if !(*percent >= 0 && *percent <= 100) {
				return bad("周额度上限需要在 0 到 100 之间")
			}
			if len(bucket) > 60 || !strings.HasSuffix(bucket, weekly) {
				return bad("只能限制每周额度")
			}
			if err := must(tx.Exec(`INSERT INTO limits SELECT ?,?,?,? WHERE EXISTS(SELECT 1 FROM accounts WHERE pool_id=? AND user_id=?)
				ON CONFLICT DO UPDATE SET percent=excluded.percent`, pool, user, bucket, *percent, pool, user)); err != nil {
				return err
			}
		}
	}
	return nil
}

const weekly = "-weekly" // how the names of the buckets end that can be limited

// settle follows up on accounts that have moved from one pool to another. Limits of users who
// have none left there go along, unless the new pool has some for them. They end if an account
// got a pool of its own. Webhooks for a pool that is gone are for the new one from now on, and do
// not repeat what they told about the window that the new one is in.
func settle(tx *sql.Tx, from, into int64, alone bool) error {
	if _, err := tx.Exec(`INSERT OR REPLACE INTO webhook_state SELECT webhook_id,?,bucket,min(level),reset_at FROM webhook_state s WHERE pool_id IN (?,?)
		AND abs(reset_at-(SELECT q.reset_at FROM quota q JOIN accounts a ON a.id=q.account_id WHERE a.pool_id=? AND q.bucket=s.bucket ORDER BY q.at DESC LIMIT 1))<=120
		GROUP BY webhook_id,bucket`, into, from, into, into); err != nil {
		return err
	}
	if !alone {
		const gone = ` WHERE pool_id=? AND user_id NOT IN (SELECT user_id FROM accounts WHERE pool_id=?)`
		if _, err := tx.Exec(`INSERT OR IGNORE INTO limits SELECT ?,user_id,bucket,percent FROM limits`+gone, into, from, from); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO limit_state SELECT webhook_id,?,user_id,bucket,began FROM limit_state`+gone, into, from, from); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE webhooks SET pools=(SELECT json_group_array(DISTINCT iif(value=?,?,value)) FROM json_each(webhooks.pools))
		WHERE EXISTS(SELECT 1 FROM json_each(webhooks.pools) WHERE value=?) AND NOT EXISTS(SELECT 1 FROM accounts WHERE pool_id=?)`, from, into, from, from); err != nil {
		return err
	}
	return removeEmptyPools(tx)
}
