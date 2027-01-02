// Package server receives usage and quota from devices and presents them.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type Config struct {
	Data    string // directory of the database
	Public  string // address used in deploy commands; derived from the request when empty
	Trusted []netip.Prefix
	Log     *log.Logger
	// AllowHTTP lets devices report over the public internet in clear text, for a trial.
	AllowHTTP bool
}

type Server struct {
	cfg    Config
	db     *sql.DB
	log    *log.Logger
	prices *priceBook
	mains  sync.Map // id of a model -> the model it is counted as, where that differs
	tries  *limiter
	hooks  *notifier
	now    func() time.Time
	write  sync.Mutex

	feedMu  sync.Mutex
	feedTry time.Time
	wakeCh  chan struct{} // asks for a price refresh
}

// Every statement runs at start, so new tables can simply be added here. Changes to
// existing tables go into migrations.
const schema = `
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS groups(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS users(id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL UNIQUE COLLATE NOCASE, password TEXT NOT NULL DEFAULT '',
  admin INTEGER NOT NULL DEFAULT 0, group_id INTEGER NOT NULL REFERENCES groups(id),
  can_deploy INTEGER NOT NULL DEFAULT 1, device_limit INTEGER NOT NULL DEFAULT 3, active INTEGER NOT NULL DEFAULT 1,
  salt BLOB NOT NULL, created_at INTEGER NOT NULL, last_login_at INTEGER NOT NULL DEFAULT 0, scopes TEXT NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS sessions(id BLOB PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS links(id BLOB PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS deploy_codes(id BLOB PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS pools(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, plan TEXT NOT NULL DEFAULT '', units REAL NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS accounts(id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key TEXT NOT NULL, email TEXT NOT NULL, alias TEXT NOT NULL DEFAULT '', plan TEXT NOT NULL DEFAULT '', pool_id INTEGER NOT NULL REFERENCES pools(id),
  seen_at INTEGER NOT NULL, UNIQUE(user_id, key));
CREATE TABLE IF NOT EXISTS devices(id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  group_id INTEGER REFERENCES groups(id), name TEXT NOT NULL, os TEXT NOT NULL, arch TEXT NOT NULL, version TEXT NOT NULL DEFAULT '', agy TEXT NOT NULL DEFAULT '',
  token BLOB UNIQUE, created_at INTEGER NOT NULL, seen_at INTEGER NOT NULL DEFAULT 0, pending INTEGER NOT NULL DEFAULT 0, problem TEXT NOT NULL DEFAULT '',
  unknown_to INTEGER REFERENCES accounts(id) ON DELETE SET NULL);
CREATE TABLE IF NOT EXISTS device_accounts(device_id INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE, account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  seen_at INTEGER NOT NULL, current INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(device_id, account_id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS buckets(bucket TEXT PRIMARY KEY, grp TEXT NOT NULL, win TEXT NOT NULL, models TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS quota(account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, bucket TEXT NOT NULL, remaining REAL NOT NULL,
  reset_at INTEGER NOT NULL, at INTEGER NOT NULL, device_id INTEGER, PRIMARY KEY(account_id, bucket)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS weeks(account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, bucket TEXT NOT NULL, reset_at INTEGER NOT NULL,
  at INTEGER NOT NULL, PRIMARY KEY(account_id, bucket, reset_at)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS held(account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, bucket TEXT NOT NULL, remaining REAL NOT NULL,
  reset_at INTEGER NOT NULL, at INTEGER NOT NULL, device_id INTEGER, since INTEGER NOT NULL, sure INTEGER NOT NULL, PRIMARY KEY(account_id, bucket)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS told(account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, bucket TEXT NOT NULL, reset_at INTEGER NOT NULL,
  remaining REAL NOT NULL, PRIMARY KEY(account_id, bucket, reset_at, remaining)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS resets(account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, bucket TEXT NOT NULL, ends INTEGER NOT NULL,
  at INTEGER NOT NULL, low REAL NOT NULL, high REAL NOT NULL, doubt INTEGER NOT NULL, sure INTEGER NOT NULL, PRIMARY KEY(account_id, bucket, at)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS levels(account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, bucket TEXT NOT NULL, slot INTEGER NOT NULL,
  at INTEGER NOT NULL, ends INTEGER NOT NULL, remaining REAL NOT NULL, PRIMARY KEY(account_id, bucket, slot)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS pool_pairs(a INTEGER NOT NULL REFERENCES pools(id) ON DELETE CASCADE, b INTEGER NOT NULL REFERENCES pools(id) ON DELETE CASCADE, PRIMARY KEY(a, b)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS models(model TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS model_main(model TEXT PRIMARY KEY, main TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS usage` + usageColumns + `;
CREATE INDEX IF NOT EXISTS usage_device ON usage(device_id);
CREATE TABLE IF NOT EXISTS seen(user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, id BLOB NOT NULL, app INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(user_id, id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS last_call(device_id INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE, account_id INTEGER NOT NULL, at INTEGER NOT NULL,
  PRIMARY KEY(device_id, account_id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS prices(model TEXT NOT NULL, source TEXT NOT NULL, from_ts INTEGER NOT NULL, over INTEGER NOT NULL,
  input REAL NOT NULL, cache_read REAL NOT NULL, cache_write REAL NOT NULL, output REAL NOT NULL, PRIMARY KEY(model, source, from_ts, over)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS feed(source TEXT NOT NULL, model TEXT NOT NULL, cost TEXT NOT NULL, PRIMARY KEY(source, model)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS webhooks(id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, name TEXT NOT NULL,
  kind TEXT NOT NULL, url TEXT NOT NULL, thresholds TEXT NOT NULL, on_reset INTEGER NOT NULL, buckets TEXT NOT NULL, pools TEXT NOT NULL,
  active INTEGER NOT NULL DEFAULT 1, last_at INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '', failures INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS webhook_state(webhook_id INTEGER NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE, pool_id INTEGER NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
  bucket TEXT NOT NULL, level REAL NOT NULL, reset_at INTEGER NOT NULL, PRIMARY KEY(webhook_id, pool_id, bucket)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS deliveries(id INTEGER PRIMARY KEY AUTOINCREMENT, webhook_id INTEGER NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
  message TEXT NOT NULL, tries INTEGER NOT NULL DEFAULT 0, next_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS limits(pool_id INTEGER NOT NULL REFERENCES pools(id) ON DELETE CASCADE, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  bucket TEXT NOT NULL, percent REAL NOT NULL, PRIMARY KEY(pool_id, user_id, bucket)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS limit_state(webhook_id INTEGER NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE, pool_id INTEGER NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, bucket TEXT NOT NULL, began INTEGER NOT NULL,
  PRIMARY KEY(webhook_id, pool_id, user_id, bucket)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS webhook_limits(webhook_id INTEGER PRIMARY KEY REFERENCES webhooks(id) ON DELETE CASCADE, wanted INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS imports(id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  device_id INTEGER REFERENCES devices(id) ON DELETE SET NULL, name TEXT NOT NULL, at INTEGER NOT NULL, made_at INTEGER NOT NULL, from_ts INTEGER NOT NULL, to_ts INTEGER NOT NULL,
  sum TEXT NOT NULL, quota TEXT NOT NULL, calls INTEGER NOT NULL DEFAULT 0, tokens INTEGER NOT NULL DEFAULT 0, undone_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS import_calls(import_id INTEGER NOT NULL REFERENCES imports(id) ON DELETE CASCADE, id BLOB NOT NULL, t INTEGER NOT NULL, account_id INTEGER NOT NULL,
  model TEXT NOT NULL, tier INTEGER NOT NULL, app INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL,
  thinking INTEGER NOT NULL, counted INTEGER NOT NULL, PRIMARY KEY(import_id, id)) WITHOUT ROWID;
`

const usageColumns = `(t INTEGER NOT NULL, device_id INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE, account_id INTEGER NOT NULL,
  model TEXT NOT NULL, tier INTEGER NOT NULL, app INTEGER NOT NULL, calls INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL,
  cache_write INTEGER NOT NULL, output INTEGER NOT NULL, thinking INTEGER NOT NULL, PRIMARY KEY(t, device_id, account_id, model, tier, app)) WITHOUT ROWID`

// migrations[i] upgrades a database from version i+1 to i+2.
var migrations = []string{
	// Also keeps the program that a call was made in; clients fill in what is known already.
	`CREATE TABLE usage_new` + usageColumns + `;
	INSERT INTO usage_new SELECT t,device_id,account_id,model,tier,0,calls,input,cache_read,cache_write,output,thinking FROM usage;
	DROP TABLE usage;
	ALTER TABLE usage_new RENAME TO usage;
	ALTER TABLE seen ADD COLUMN app INTEGER NOT NULL DEFAULT 0;`,
	// Asking for the quota used to be on or off.
	`INSERT INTO settings SELECT 'pace','{"quota_query":"off","quota_idle":60}' FROM settings WHERE key='quota_poll' AND value='false';
	DELETE FROM settings WHERE key='quota_poll';`,
	// Sub-users used to have one scope, and the same rights in all of it.
	`ALTER TABLE users ADD COLUMN scopes TEXT NOT NULL DEFAULT '{}';
	UPDATE users SET scopes=(SELECT json_object('own',json(r),'group',json(iif(scope='group' OR here,r,'{}')),'all',json(iif(scope='all',r,'{}')),
		'groups',json((SELECT json_group_object(value,json(r)) FROM json_each(scope_groups) WHERE scope='groups' AND value<>group_id)))
		FROM (SELECT json_object('usage',json(iif(see_usage,'true','false')),'quota',json(iif(see_quota,'true','false')),
			'accounts',json(iif(see_accounts,'true','false')),'devices',json(iif(see_devices,'true','false'))) AS r,
			scope='groups' AND EXISTS(SELECT 1 FROM json_each(scope_groups) WHERE value=group_id) AS here));
	ALTER TABLE users DROP COLUMN scope; ALTER TABLE users DROP COLUMN scope_groups; ALTER TABLE users DROP COLUMN see_usage;
	ALTER TABLE users DROP COLUMN see_quota; ALTER TABLE users DROP COLUMN see_accounts; ALTER TABLE users DROP COLUMN see_devices;`,
}

func Open(cfg Config) (*Server, error) {
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "", log.LstdFlags)
	}
	if err := os.MkdirAll(cfg.Data, 0o700); err != nil {
		return nil, err
	}
	p, err := filepath.Abs(filepath.Join(cfg.Data, "agy-meter.db"))
	if err != nil {
		return nil, err
	}
	// SQLite sorts large results in temporary files. A container may have no place for them,
	// for example when its file system is read-only; then the data directory has to do.
	if f, err := os.CreateTemp("", "agy-meter-*"); err == nil {
		f.Close()
		os.Remove(f.Name())
	} else {
		os.Setenv("SQLITE_TMPDIR", filepath.Dir(p))
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(p)}
	db, err := sql.Open("sqlite", u.String()+"?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=journal_size_limit(16777216)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	s := &Server{cfg: cfg, db: db, log: cfg.Log, tries: newLimiter(), now: time.Now, wakeCh: make(chan struct{}, 1)}
	s.hooks = newNotifier(s)
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	os.Chmod(p, 0o600)
	if s.prices, err = s.loadPrices(); err == nil {
		err = s.groupModels(context.Background())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Server) Close() error { return s.db.Close() }

// Backup writes a consistent copy of the database while the server keeps running.
func (s *Server) Backup(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s 已存在", path)
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func (s *Server) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(migrations)+1 {
		return fmt.Errorf("数据库来自更新的版本（%d），请使用更新的程序", v)
	}
	for ; v > 0 && v <= len(migrations); v++ {
		err := s.tx(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(migrations[v-1] + fmt.Sprintf(`PRAGMA user_version = %d`, v+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("升级数据库到版本 %d 失败：%w", v+1, err)
		}
	}
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	if _, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, len(migrations)+1)); err != nil {
		return err
	}
	// Up to 0.2.5 only the slot of a call was kept. This also makes up for a return to one of those.
	if _, err := s.db.Exec(`INSERT INTO last_call SELECT device_id,account_id,max(t) FROM usage WHERE account_id>0 AND t<=? GROUP BY 1,2
		ON CONFLICT DO UPDATE SET at=excluded.at WHERE excluded.at>at`, s.now().Unix()); err != nil {
		return err
	}
	// The same goes for weeks, of which older versions only know the last one.
	if _, err := s.db.Exec(`INSERT INTO weeks SELECT account_id,bucket,reset_at,at FROM quota q WHERE bucket LIKE '%' || ? AND reset_at>0
		AND NOT EXISTS(SELECT 1 FROM weeks w WHERE w.account_id=q.account_id AND w.bucket=q.bucket AND abs(w.reset_at-q.reset_at)<=120)`, weekly); err != nil {
		return err
	}
	// Nor do they keep what was told about the running windows.
	for _, q := range []string{`INSERT OR IGNORE INTO told SELECT account_id,bucket,reset_at,remaining FROM quota WHERE reset_at>?`,
		fmt.Sprintf(`INSERT OR IGNORE INTO levels SELECT account_id,bucket,at/%d,at,reset_at,remaining FROM quota WHERE reset_at>?`, slot)} {
		if _, err := s.db.Exec(q, s.now().Unix()); err != nil {
			return err
		}
	}
	// They also move accounts between pools without their limits.
	if err := s.tx(context.Background(), removeEmptyPools); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO groups(name) SELECT '我的设备' WHERE NOT EXISTS (SELECT 1 FROM groups)`)
	return err
}

// Run performs periodic work until ctx ends.
func (s *Server) Run(ctx context.Context) {
	go s.hooks.run(ctx)
	go s.refreshLoop(ctx)
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		now := s.now().Unix()
		// While requests keep coming in, the log is never short enough to start over.
		s.write.Lock()
		s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		s.write.Unlock()
		for _, q := range []string{`DELETE FROM sessions WHERE expires_at<?`, `DELETE FROM links WHERE expires_at<?`, `DELETE FROM deploy_codes WHERE expires_at<?`} {
			if _, err := s.db.Exec(q, now); err != nil {
				s.log.Print(err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tx runs a write transaction. Writers queue up here, because SQLite itself makes them
// poll for the lock and lets some of them starve.
func (s *Server) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	s.write.Lock()
	defer s.write.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// setting decodes a stored setting into v and leaves v alone when there is none.
func setting(ctx context.Context, q querier, key string, v any) error {
	var text string
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, key).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(text), v)
}

func putSetting(ctx context.Context, q querier, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO settings VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, string(b))
	return err
}

// secret returns a random token and the hash under which it is stored.
func secret() (token string, id []byte) {
	b := make([]byte, 32)
	rand.Read(b)
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, digest(token)
}

func digest(token string) []byte { h := sha256.Sum256([]byte(token)); return h[:] }

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }
