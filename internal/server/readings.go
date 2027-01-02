package server

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"time"

	"agy-meter/internal/api"
)

// Readings come from two sources, and both are reported as of now. "agy usage" asks Google every
// time. The screen of agy passes on what it was told last, and after a rest that is at first what it
// was told before, maybe days ago, until an answer arrives. Such readings name no window. They do not
// count if they only repeat something. What is left of a window says nothing about that: it goes up
// when Google gives back what it has set aside for a call, or resets the quota, which does not change
// when the window ends.

// state is what a reading tells about a window.
type state struct {
	left      float64
	reset, at int64 // reset is 0 if the window has not begun, and whenever all of it is left
}

// How a reading goes with the one before it.
const (
	fits  = iota
	same  // it is about the same window
	early // about a window that began before the other one was over
	clash // about one that had begun already when the other one was read, or all is left although that is running
)

// full reports whether all is left. That does not mean that the window has not begun.
func (r state) full() bool { return r.reset == 0 && r.left > .999 }

// whole is how much is left when clients no longer say when the window ends. What is stored then has
// been carried over from the reading before.
const whole = .999999

// goesWith compares a reading with an earlier one of a window of this length.
func (r state) goesWith(c state, length int64) int {
	for _, x := range []*state{&r, &c} {
		if x.left >= whole {
			x.reset = 0
		}
	}
	began := r.reset - length
	switch {
	case r.reset > 0 && c.reset > 0 && abs(r.reset-c.reset) <= 120:
		return same
	case r.reset > 0 && c.reset > 0 && began < c.at-600:
		return clash
	case r.reset > 0 && c.reset > r.at:
		return early
	case r.full() && c.reset > r.at:
		return clash
	}
	return fits
}

// agrees reports whether two readings can be about one window.
func (r state) agrees(o state) bool {
	return r.reset == 0 && o.reset == 0 || r.reset > 0 && o.reset > 0 && abs(r.reset-o.reset) <= 120
}

func bucketLength(bucket string) int64 {
	_, window, _ := strings.Cut(bucket, "-")
	return int64(windowLength(window) / time.Second)
}

// snapshot is all that one answer of agy told about an account.
type snapshot struct {
	account, device, at int64
	live                bool // it comes from "agy usage"
	states              map[string]state
}

// takeReadings stores the readings of a report.
func takeReadings(tx *sql.Tx, device int64, accounts map[string]int64, in []api.Reading, skew, now int64) error {
	var all []*snapshot
	for _, q := range in {
		id, ok := accounts[q.Acct]
		if !ok || id <= 0 || q.Bucket == "" || len(q.Bucket) > 60 || !(q.Remaining >= 0 && q.Remaining <= 1) {
			continue
		}
		// The status line only knows bucket ids; their meaning comes from agy usage.
		if _, err := tx.Exec(`INSERT INTO buckets VALUES(?,?,?,?) ON CONFLICT DO UPDATE SET grp=excluded.grp, win=excluded.win, models=excluded.models WHERE excluded.win<>''`,
			q.Bucket, clip(q.Group, 60), clip(q.Window, 20), clip(q.Models, 400)); err != nil {
			return err
		}
		at := min(q.At+skew, now)
		i := slices.IndexFunc(all, func(x *snapshot) bool { return x.account == id && x.at == at })
		if i < 0 {
			i, all = len(all), append(all, &snapshot{account: id, device: device, at: at, states: map[string]state{}})
		}
		all[i].live = all[i].live || q.Window != ""
		all[i].states[q.Bucket] = state{q.Remaining, max(q.ResetAt, 0), at}
	}
	for _, x := range all {
		if err := x.take(tx); err != nil {
			return err
		}
	}
	return nil
}

// take stores a snapshot, unless it is outdated or about another quota than that of the pool. An
// administrator is asked about the latter.
func (x *snapshot) take(tx *sql.Tx) error {
	last, others, err := x.pool(tx)
	if err != nil {
		return err
	}
	changed, repeated, foreign, own := 0, 0, false, false
	for bucket, r := range x.states {
		if r.reset > 0 && r.reset <= x.at {
			if !x.live {
				return nil // its window is over, so it is from before a rest
			}
			r.reset = 0 // agy reports the epoch when nothing is scheduled
			x.states[bucket] = r
		}
		c, ok := last[bucket]
		if !ok || c.at > x.at {
			changed++
			continue
		}
		how, known := r.goesWith(c, bucketLength(bucket)), false
		if r.reset > 0 && (how == early || how == clash) && strings.HasSuffix(bucket, weekly) {
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM weeks w JOIN accounts a ON a.id=w.account_id WHERE a.pool_id=(SELECT pool_id FROM accounts WHERE id=?)
				AND w.bucket=? AND abs(w.reset_at-?)<=120)`, x.account, bucket, r.reset).Scan(&known); err != nil {
				return err
			}
			foreign = foreign || !known
		}
		own = own || how == same && strings.HasSuffix(bucket, weekly)
		if r.full() && how == fits || r.agrees(c) && abs64(r.left-c.left) < 1e-9 { // the former is known once a window is over
			continue
		}
		changed++
		again, err := x.again(tx, bucket, r, how, known)
		if err != nil {
			return err
		}
		if again {
			repeated++
		}
	}
	if err := x.remember(tx); err != nil {
		return err
	}
	if !x.live && changed == 0 { // it may be outdated all the same, so it does not tell how things are now
		_, err := tx.Exec(`DELETE FROM held WHERE account_id=? AND sure=0`, x.account)
		return err
	}
	if !x.live && changed == repeated {
		since, err := x.hold(tx, false)
		if err != nil || x.at-since < 240 {
			return err // if it was outdated, the answer has arrived long before that
		}
	}
	moved := foreign && !own
	if moved && len(others) > 0 {
		switch agreed, err := x.agreed(tx, others, last); {
		case err != nil:
			return err
		case agreed == 0:
			_, err := x.hold(tx, true)
			return err
		default: // the pool has moved on
			if err := adopt(tx, agreed); err != nil {
				return err
			}
		}
	}
	for bucket, r := range x.states {
		ends, before := r.reset, last[bucket]
		if !moved && before.reset > x.at && (r.left >= whole || r.agrees(before)) { // as far as one can tell, the window goes on
			if r.left >= whole {
				ends = before.reset
			}
			if err := x.risen(tx, bucket, r, before, len(others) == 0); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO quota VALUES(?,?,?,?,?,?) ON CONFLICT DO UPDATE SET remaining=excluded.remaining, reset_at=excluded.reset_at,
			at=excluded.at, device_id=excluded.device_id WHERE excluded.at>=at`, x.account, bucket, r.left, ends, x.at, x.device); err != nil {
			return err
		}
		if ends > x.at {
			if _, err := tx.Exec(`INSERT INTO levels VALUES(?,?,?,?,?,?) ON CONFLICT DO UPDATE SET at=excluded.at, ends=excluded.ends, remaining=excluded.remaining
				WHERE excluded.at>=at`, x.account, bucket, x.at/slot, x.at, ends, r.left); err != nil {
				return err
			}
		}
		if r.reset > 0 && strings.HasSuffix(bucket, weekly) {
			if err := keepWeek(tx, x.account, bucket, r.reset, x.at); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`DELETE FROM levels WHERE account_id=? AND ends<=?`, x.account, x.at-week); err != nil {
		return err // no window that was running at the same time is left
	}
	_, err = tx.Exec(`DELETE FROM held WHERE account_id=? AND at<=?`, x.account, x.at)
	return err
}

// again reports whether the account can have told this before. known says that it is about an earlier
// week of the pool.
func (x *snapshot) again(tx *sql.Tx, bucket string, r state, how int, known bool) (before bool, err error) {
	if known || how == clash && r.full() { // the latter is from before the window, unless Google has reset the quota
		return true, nil
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM told WHERE account_id=? AND bucket=? AND abs(remaining-?)<1e-9 AND abs(reset_at-?)<=120)`,
		x.account, bucket, r.left, r.reset).Scan(&before)
	return before, err
}

// remember writes down what was told about the running windows, for as long as they can last.
func (x *snapshot) remember(tx *sql.Tx) error {
	for bucket, r := range x.states {
		if r.reset > 0 {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO told VALUES(?,?,?,?)`, x.account, bucket, r.reset, r.left); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(`DELETE FROM told WHERE account_id=? AND reset_at<=?`, x.account, x.at)
	return err
}

// pool returns the latest reading of each bucket of the pool, and who else has read it within a week.
func (x *snapshot) pool(tx *sql.Tx) (last map[string]state, others []int64, err error) {
	rows, err := tx.Query(`SELECT a.id,coalesce(q.bucket,''),coalesce(q.remaining,0),coalesce(q.reset_at,0),coalesce(q.at,0) FROM accounts a LEFT JOIN quota q ON q.account_id=a.id
		WHERE a.pool_id=(SELECT pool_id FROM accounts WHERE id=?) ORDER BY q.at`, x.account)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	last = map[string]state{}
	for rows.Next() {
		var id int64
		var bucket string
		var c state
		if err := rows.Scan(&id, &bucket, &c.left, &c.reset, &c.at); err != nil {
			return nil, nil, err
		}
		if id != x.account && c.at > x.at-week && !slices.Contains(others, id) {
			others = append(others, id)
		}
		if bucket != "" {
			last[bucket] = c
		}
	}
	return last, others, rows.Err()
}

// held returns what is held back of an account, and since when it has said so.
func held(tx *sql.Tx, account int64) (states map[string]state, since int64, sure bool, err error) {
	rows, err := tx.Query(`SELECT bucket,remaining,reset_at,at,since,sure FROM held WHERE account_id=?`, account)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	states = map[string]state{}
	for rows.Next() {
		var bucket string
		var r state
		if err := rows.Scan(&bucket, &r.left, &r.reset, &r.at, &since, &sure); err != nil {
			return nil, 0, false, err
		}
		states[bucket] = r
	}
	return states, since, sure, rows.Err()
}

// hold keeps a snapshot aside. It returns since when the account goes on like that. Clients repeat
// what has not changed every five minutes.
func (x *snapshot) hold(tx *sql.Tx, sure bool) (since int64, err error) {
	before, since, was, err := held(tx, x.account)
	if err != nil {
		return 0, err
	}
	agree := len(before) > 0
	for bucket, r := range x.states {
		o, ok := before[bucket]
		agree = agree && (!ok || r.agrees(o) && (was || x.at-o.at < 900))
	}
	if !agree {
		since, was = x.at, false
	}
	if _, err := tx.Exec(`DELETE FROM held WHERE account_id=?`, x.account); err != nil {
		return 0, err
	}
	for bucket, r := range x.states {
		if _, err := tx.Exec(`INSERT INTO held VALUES(?,?,?,?,?,?,?,?)`, x.account, bucket, r.left, r.reset, x.at, x.device, since, sure || was); err != nil {
			return 0, err
		}
	}
	return since, nil
}

// agreed returns another member whose surely held back reading goes with this one, or 0.
func (x *snapshot) agreed(tx *sql.Tx, others []int64, last map[string]state) (int64, error) {
	for _, id := range others {
		states, _, sure, err := held(tx, id)
		if err != nil {
			return 0, err
		}
		agree := sure
		for bucket, r := range x.states {
			if c, ok := last[bucket]; ok && strings.HasSuffix(bucket, weekly) {
				if how := r.goesWith(c, bucketLength(bucket)); how == early || how == clash {
					o, told := states[bucket]
					agree = agree && told && r.goesWith(o, bucketLength(bucket)) <= same
				}
			}
		}
		if agree {
			return id, nil
		}
	}
	return 0, nil
}

// adopt takes over what was held back of an account.
func adopt(tx *sql.Tx, account int64) error {
	states, _, _, err := held(tx, account)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO quota SELECT account_id,bucket,remaining,reset_at,at,device_id FROM held WHERE account_id=?
		ON CONFLICT DO UPDATE SET remaining=excluded.remaining, reset_at=excluded.reset_at, at=excluded.at, device_id=excluded.device_id WHERE excluded.at>=at`, account); err != nil {
		return err
	}
	for bucket, r := range states {
		if r.reset > 0 && strings.HasSuffix(bucket, weekly) {
			if err := keepWeek(tx, account, bucket, r.reset, r.at); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(`DELETE FROM held WHERE account_id=?`, account)
	return err
}

// belong takes the reading of an account for that of its pool. Others that say something else have to
// be read again.
func belong(tx *sql.Tx, account int64) error {
	if err := adopt(tx, account); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM quota WHERE account_id<>?1 AND account_id IN (SELECT id FROM accounts WHERE pool_id=(SELECT pool_id FROM accounts WHERE id=?1))
		AND EXISTS(SELECT 1 FROM quota mine WHERE mine.account_id=?1 AND mine.bucket=quota.bucket AND abs(mine.reset_at-quota.reset_at)>120)`, account)
	return err
}

// strangers finds the accounts of each pool whose readings were held back because they are about
// another quota, as long as that shows. Older versions leave them there when they store later ones.
func (s *Server) strangers(ctx context.Context, pools map[int64]*pool, now int64) (map[int64][]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.pool_id,h.account_id,h.bucket,h.remaining,h.reset_at,h.at FROM held h JOIN accounts a ON a.id=h.account_id
		WHERE h.sure=1 AND NOT EXISTS(SELECT 1 FROM quota q WHERE q.account_id=h.account_id AND q.at>h.at) ORDER BY 2,3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var id, account int64
		var bucket string
		var r state
		if err := rows.Scan(&id, &account, &bucket, &r.left, &r.reset, &r.at); err != nil {
			return nil, err
		}
		p := pools[id]
		if p == nil || !p.Shared || !strings.HasSuffix(bucket, weekly) || r.reset > 0 && r.reset <= now {
			continue
		}
		var c state // the latest of the others
		for other, m := range p.raw {
			if g := m[bucket]; other != account && g != nil && g.At > c.at {
				c = state{g.Remaining, g.ResetAt, g.At}
			}
		}
		if c.at == 0 || slices.Contains(out[id], account) || c.at >= r.at && c.goesWith(r, bucketLength(bucket)) <= same {
			continue // what the others say may just have come after it
		}
		r.at = now
		if how := r.goesWith(c, bucketLength(bucket)); how == early || how == clash {
			out[id] = append(out[id], account)
		}
	}
	return out, rows.Err()
}

// odd lists the accounts whose readings do not go with their pool, for the banner of the panel.
func (s *Server) odd(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	all, err := s.poolsFor(r.Context(), v, false)
	if err != nil {
		return err
	}
	type account struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		Pool     int64  `json:"pool"`
		PoolName string `json:"pool_name"`
	}
	out := []account{}
	for _, p := range all.Pools {
		for _, a := range p.Odd {
			out = append(out, account{a.ID, a.Name, p.ID, p.Name})
		}
	}
	slices.SortFunc(out, func(a, b account) int {
		return cmp.Or(strings.Compare(a.PoolName, b.PoolName), strings.Compare(a.Name, b.Name))
	})
	return reply(w, out)
}
