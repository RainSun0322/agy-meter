package client

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agy-meter/internal/agydb"
	"agy-meter/internal/api"
)

// Queue is the local ledger: which calls were seen, and what is still to be sent.
type Queue struct{ db *sql.DB }

const queueSchema = `
CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, stamp TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS calls(id TEXT PRIMARY KEY, ts INTEGER NOT NULL, acct TEXT NOT NULL, model TEXT NOT NULL, label TEXT NOT NULL,
  input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL, thinking INTEGER NOT NULL,
  sent INTEGER NOT NULL DEFAULT 0, app TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS calls_unsent ON calls(ts) WHERE sent = 0;
CREATE TABLE IF NOT EXISTS readings(seq INTEGER PRIMARY KEY, acct TEXT NOT NULL, bucket TEXT NOT NULL, grp TEXT NOT NULL, win TEXT NOT NULL,
  models TEXT NOT NULL, remaining REAL NOT NULL, reset_at INTEGER NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS signins(home TEXT NOT NULL, ts INTEGER NOT NULL, key TEXT NOT NULL, email TEXT NOT NULL, plan TEXT NOT NULL, PRIMARY KEY(home, ts));
`

func OpenQueue() (*Queue, error) {
	p := filepath.ToSlash(file("queue.db"))
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(queueSchema); err != nil {
		db.Close()
		return nil, err
	}
	q := &Queue{db}
	if err := q.upgrade(); err != nil {
		db.Close()
		return nil, err
	}
	return q, nil
}

// upgrade takes over what earlier versions kept: 0.1.0 knew only one home, and up to 0.2.0
// nobody asked which program made a call. Reading all files again finds that out.
func (q *Queue) upgrade() error {
	var logins, app int
	if err := q.db.QueryRow(`SELECT (SELECT count(*) FROM sqlite_master WHERE type='table' AND name='logins'),
		(SELECT count(*) FROM pragma_table_info('calls') WHERE name='app')`).Scan(&logins, &app); err != nil {
		return err
	}
	if logins > 0 {
		if _, err := q.db.Exec(`BEGIN IMMEDIATE; INSERT OR IGNORE INTO signins SELECT '',ts,key,email,plan FROM logins; DROP TABLE logins; COMMIT`); err != nil {
			return err
		}
	}
	if app == 0 {
		if _, err := q.db.Exec(`BEGIN IMMEDIATE; ALTER TABLE calls ADD COLUMN app TEXT NOT NULL DEFAULT ''; DELETE FROM files; COMMIT`); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) Close() { q.db.Close() }

// ForgetHistory drops the ledger when the device moves to another server or owner, which
// knows none of the calls yet. Ids and account keys differ there as well, so that keeping
// anything would leave gaps or count calls twice. The background process must have ended.
func ForgetHistory() error {
	for _, name := range []string{"queue.db", "queue.db-wal", "queue.db-shm", "statusline.json", "state.json"} {
		if err := os.Remove(file(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (q *Queue) stamps() (map[string]string, error) {
	rows, err := q.db.Query(`SELECT path, stamp FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var p, s string
		if err := rows.Scan(&p, &s); err != nil {
			return nil, err
		}
		m[p] = s
	}
	return m, rows.Err()
}

func stampText(s agydb.Stamp) string { return fmt.Sprint(s) }

// unseen reports whether there is any call that the ledger does not have yet.
func (q *Queue) unseen(cfg *Config, calls []agydb.Call) bool {
	for _, c := range calls {
		var n int
		if q.db.QueryRow(`SELECT 1 FROM calls WHERE id=?`, cfg.callID(c.ID)).Scan(&n) != nil {
			return true
		}
	}
	return false
}

// addCalls stores the calls of one database together with its stamp, and returns the accounts
// of those that have to be sent. acct decides whom a call belongs to by its time, app which
// program made it. Calls that were sent without the program go out again.
func (q *Queue) addCalls(cfg *Config, path, stamp string, calls []agydb.Call, acct func(ts int64) string, app func(origin int) string) (used map[string]bool, err error) {
	tx, err := q.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	used = map[string]bool{}
	for _, c := range calls {
		ts := c.Time.Unix()
		who := acct(ts)
		r, err := tx.Exec(`INSERT INTO calls(id,ts,acct,model,label,input,cache_read,cache_write,output,thinking,app) VALUES(?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT DO UPDATE SET app=excluded.app, sent=0 WHERE app=''`,
			cfg.callID(c.ID), ts, who, c.Model, c.Label, c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Thinking, app(c.Origin))
		if err != nil {
			return nil, err
		}
		if n, _ := r.RowsAffected(); n > 0 {
			used[who] = true
		}
	}
	if _, err := tx.Exec(`INSERT INTO files VALUES(?,?) ON CONFLICT(path) DO UPDATE SET stamp=excluded.stamp`, path, stamp); err != nil {
		return nil, err
	}
	return used, tx.Commit()
}

// lastUsed returns when each account was last used on this device.
func (q *Queue) lastUsed() (map[string]int64, error) {
	rows, err := q.db.Query(`SELECT acct,max(ts) FROM calls GROUP BY acct`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var acct string
		var ts int64
		if err := rows.Scan(&acct, &ts); err != nil {
			return nil, err
		}
		out[acct] = ts
	}
	return out, rows.Err()
}

// login is an entry of the ledger: who is signed in to a home from some time on. The key is
// empty from when on nobody knows.
type login struct {
	ts               int64
	key, email, plan string
}

// waiting starts what calls get instead of an account while nobody knows that of their home.
// Once it is known they get the right one, and those that were sent already go out again.
// Until then the server counts them as unattributed; it is never told of this.
const waiting = "?"

// attributeFor is how far that goes back. After a longer time somebody else may well have been
// signed in.
const attributeFor = 24 * time.Hour

// setLogin adds an entry to the ledger, unless it says nothing new, and returns the one before.
func (q *Queue) setLogin(home string, l login) (last login, err error) {
	last, err = q.lastLogin(home)
	if err != nil || last.ts > 0 && l.key == last.key && (l.plan == "" || l.plan == last.plan) {
		return last, err
	}
	tx, err := q.db.Begin()
	if err != nil {
		return last, err
	}
	defer tx.Rollback()
	from := max(l.ts, last.ts)
	if l.key != "" && last.key == "" && last.ts > 0 {
		from = max(last.ts, l.ts-int64(attributeFor/time.Second))
		if _, err := tx.Exec(`UPDATE calls SET acct=?, sent=0 WHERE acct=? AND ts>=?`, l.key, waiting+home, from); err != nil {
			return last, err
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO signins VALUES(?,?,?,?,?)`, home, from, l.key, l.email, l.plan); err != nil {
		return last, err
	}
	return last, tx.Commit()
}

func (q *Queue) lastLogin(home string) (l login, err error) {
	err = q.db.QueryRow(`SELECT ts,key,email,plan FROM signins WHERE home=? ORDER BY ts DESC LIMIT 1`, home).Scan(&l.ts, &l.key, &l.email, &l.plan)
	if err == sql.ErrNoRows {
		err = nil
	}
	return
}

// homes lists where somebody is signed in, as far as the ledger knows.
func (q *Queue) homes() (out []string, err error) {
	rows, err := q.db.Query(signedInNow)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var home, key string
		if err := rows.Scan(&home, &key); err != nil {
			return nil, err
		}
		out = append(out, home)
	}
	return out, rows.Err()
}

const signedInNow = `SELECT home,key FROM signins s WHERE key<>'' AND ts=(SELECT max(ts) FROM signins WHERE home=s.home)`

// loginAt returns a lookup of the account that was signed in to a home at a given time, or of
// what to put down while that is not known. Calls from before the first entry stay unattributed.
func (q *Queue) loginAt(home string) (func(ts int64) string, error) {
	rows, err := q.db.Query(`SELECT ts,key FROM signins WHERE home=? ORDER BY ts DESC`, home)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []login
	for rows.Next() {
		var l login
		if err := rows.Scan(&l.ts, &l.key); err != nil {
			return nil, err
		}
		all = append(all, l)
	}
	return func(ts int64) string {
		for _, l := range all {
			if l.ts <= ts {
				return cmp.Or(l.key, waiting+home)
			}
		}
		return ""
	}, rows.Err()
}

func (q *Queue) addReadings(rs []api.Reading) error {
	for _, r := range rs {
		if _, err := q.db.Exec(`INSERT INTO readings(acct,bucket,grp,win,models,remaining,reset_at,at) VALUES(?,?,?,?,?,?,?,?)`,
			r.Acct, r.Bucket, r.Group, r.Window, r.Models, r.Remaining, r.ResetAt, r.At); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) pending() (n int, err error) {
	err = q.db.QueryRow(`SELECT (SELECT count(*) FROM calls WHERE sent=0) + (SELECT count(*) FROM readings)`).Scan(&n)
	return
}

// whoIsIn adds the accounts that were ever signed in to a report.
func (q *Queue) whoIsIn(rep *api.Report) error {
	rows, err := q.db.Query(signedInNow)
	if err != nil {
		return err
	}
	current := map[string]bool{}
	for rows.Next() {
		var home, key string
		if err := rows.Scan(&home, &key); err != nil {
			rows.Close()
			return err
		}
		current[key] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = q.db.Query(`SELECT key,email,plan FROM signins WHERE key<>'' AND key<>? ORDER BY ts`, api.AcctAPIKey)
	if err != nil {
		return err
	}
	defer rows.Close()
	accts := map[string]int{}
	for rows.Next() {
		a := api.Account{}
		if err := rows.Scan(&a.Key, &a.Email, &a.Plan); err != nil {
			return err
		}
		a.Current = current[a.Key]
		if i, ok := accts[a.Key]; ok {
			rep.Accounts[i] = a
			continue
		}
		accts[a.Key] = len(rep.Accounts)
		rep.Accounts = append(rep.Accounts, a)
	}
	return rows.Err()
}

// batch fills a report with the oldest unsent data. The returned function forgets it
// once the server has confirmed.
func (q *Queue) batch(rep *api.Report) (done func() error, err error) {
	rows, err := q.db.Query(`SELECT id,ts,acct,model,label,input,cache_read,cache_write,output,thinking,app FROM calls WHERE sent=0 ORDER BY ts LIMIT ?`, api.MaxBatch)
	if err != nil {
		return nil, err
	}
	var accts []string
	for rows.Next() {
		var c api.Call
		if err := rows.Scan(&c.ID, &c.TS, &c.Acct, &c.Model, &c.Label, &c.Input, &c.CacheRead, &c.CacheWrite, &c.Output, &c.Thinking, &c.App); err != nil {
			rows.Close()
			return nil, err
		}
		accts = append(accts, c.Acct)
		if strings.HasPrefix(c.Acct, waiting) {
			c.Acct = ""
		}
		rep.Usage = append(rep.Usage, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var last int64
	rows, err = q.db.Query(`SELECT seq,acct,bucket,grp,win,models,remaining,reset_at,at FROM readings ORDER BY seq LIMIT ?`, api.MaxBatch)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r api.Reading
		if err := rows.Scan(&last, &r.Acct, &r.Bucket, &r.Group, &r.Window, &r.Models, &r.Remaining, &r.ResetAt, &r.At); err != nil {
			rows.Close()
			return nil, err
		}
		rep.Quota = append(rep.Quota, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	calls := rep.Usage
	return func() error {
		tx, err := q.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for i, c := range calls { // more may have become known since
			if _, err := tx.Exec(`UPDATE calls SET sent=1 WHERE id=? AND acct=? AND app=?`, c.ID, accts[i], c.App); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM readings WHERE seq<=?`, last); err != nil {
			return err
		}
		return tx.Commit()
	}, nil
}
