package server

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"

	"agy-meter/internal/api"
	"agy-meter/internal/offline"
)

const (
	maxReport = 4 << 20 // after decompression
	maxTokens = 1 << 32
	away      = 15 * 60 // seconds without a sign of life: three heartbeats were missed
)

func readReport(w http.ResponseWriter, r *http.Request, v any) error {
	body := io.Reader(http.MaxBytesReader(w, r.Body, maxReport))
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(body)
		if err != nil {
			return bad("无法解压请求")
		}
		body = z
	}
	b, err := io.ReadAll(io.LimitReader(body, maxReport+1))
	if err != nil || len(b) > maxReport {
		return bad("请求过大或不完整")
	}
	if err := json.Unmarshal(b, v); err != nil {
		return bad("请求格式错误")
	}
	return nil
}

func clip(s string, n int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "")
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n])
	}
	return s
}

const codeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ" // no characters that look alike

func normalizeCode(c string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(codeAlphabet, r) {
			return r
		}
		return -1
	}, strings.ToUpper(c))
}

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) error {
	var in api.EnrollRequest
	if err := readReport(w, r, &in); err != nil {
		return err
	}
	ctx, now, key := r.Context(), s.now(), "code|"+s.clientIP(r).String()
	if s.tries.wait(now, key) > 0 {
		return &fail{http.StatusTooManyRequests, "尝试过于频繁，请稍后再试"}
	}
	name := clip(in.Name, 40)
	if name == "" {
		name = "未命名设备"
	}
	token, id := secret()
	var out api.EnrollReply
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var user, expires int64
		var active, admin, deploy bool
		var limit, have int
		err := tx.QueryRow(`SELECT u.id,u.username,u.salt,u.active,u.admin,u.can_deploy,u.device_limit,c.expires_at,
			(SELECT count(*) FROM devices WHERE user_id=u.id AND token IS NOT NULL)
			FROM deploy_codes c JOIN users u ON u.id=c.user_id WHERE c.id=?`, digest(normalizeCode(in.Code))).
			Scan(&user, &out.Owner, &out.Salt, &active, &admin, &deploy, &limit, &expires, &have)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && expires < now.Unix()) {
			s.tries.fail(now, key, 10)
			return bad("部署码无效或已过期，请重新获取")
		}
		if err != nil {
			return err
		}
		if !admin && (!active || !deploy) {
			return &fail{http.StatusForbidden, "该子用户没有部署权限"}
		}
		renew := func(device int64) error {
			_, err := tx.Exec(`UPDATE devices SET os=?,arch=?,version=?,token=? WHERE id=?`, clip(in.OS, 20), clip(in.Arch, 20), clip(in.Version, 40), id, device)
			return err
		}
		var same int64
		err = tx.QueryRow(`SELECT id,name FROM devices WHERE user_id=? AND token=?`, user, in.Previous).Scan(&same, &name)
		if err == nil {
			return renew(same)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if have >= limit {
			return &fail{http.StatusForbidden, fmt.Sprintf("已达到设备数上限（%d 台），请先卸载旧设备上的客户端，或由管理员停用旧设备", limit)}
		}
		// Names stay unique per owner, so that two servers called "ubuntu" can be told apart.
		// A device that was uninstalled or switched off goes on under its old name and history.
		for i, base := 2, name; ; i++ {
			var old int64
			var gone bool
			err := tx.QueryRow(`SELECT id,token IS NULL FROM devices WHERE user_id=? AND name=? ORDER BY token IS NULL DESC LIMIT 1`, user, name).Scan(&old, &gone)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
			if gone {
				return renew(old)
			}
			name = fmt.Sprintf("%s-%d", base, i)
		}
		_, err = tx.Exec(`INSERT INTO devices(user_id,name,os,arch,version,token,created_at) VALUES(?,?,?,?,?,?,?)`,
			user, name, clip(in.OS, 20), clip(in.Arch, 20), clip(in.Version, 40), id, now.Unix())
		return err
	})
	if err != nil {
		return err
	}
	out.Token, out.Device = token, name
	s.log.Printf("设备「%s」已注册，归属 %s", name, out.Owner)
	return reply(w, out)
}

type device struct {
	id, user  int64
	unknownTo sql.NullInt64
}

func (s *Server) deviceOf(r *http.Request) (*device, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, &fail{http.StatusUnauthorized, "缺少设备令牌"}
	}
	d := new(device)
	var active, admin bool
	err := s.db.QueryRowContext(r.Context(), `SELECT d.id,d.user_id,d.unknown_to,u.active,u.admin FROM devices d JOIN users u ON u.id=d.user_id WHERE d.token=?`, digest(token)).
		Scan(&d.id, &d.user, &d.unknownTo, &active, &admin)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active && !admin) {
		return nil, &fail{http.StatusUnauthorized, "设备已停用"}
	}
	return d, err
}

// leave is the last thing an uninstalled client says. Its statistics stay, and its place
// is free for another device.
func (s *Server) leave(w http.ResponseWriter, r *http.Request) error {
	d, err := s.deviceOf(r)
	if err != nil {
		return err
	}
	var name string
	err = s.tx(r.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow(`UPDATE devices SET token=NULL,pending=0,problem='' WHERE id=? RETURNING name`, d.id).Scan(&name)
	})
	if err != nil {
		return err
	}
	s.log.Printf("设备「%s」已卸载客户端", name)
	return done(w)
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request) error {
	d, err := s.deviceOf(r)
	if err != nil {
		return err
	}
	var in api.Report
	if err := readReport(w, r, &in); err != nil {
		return err
	}
	if in.Schema != api.Schema {
		return bad("客户端与服务端版本不匹配，请更新客户端")
	}
	if len(in.Usage) > api.MaxBatch || len(in.Quota) > api.MaxBatch || len(in.Accounts) > 100 {
		return bad("单次上报的数据过多")
	}
	out := api.Reply{ServerTime: s.now().Unix(), Version: api.Version, QuotaAt: map[string]int64{}}
	models, err := s.store(r.Context(), d, &in, &out)
	if err != nil {
		return err
	}
	if len(models) > 0 {
		if err := errors.Join(s.groupModels(r.Context()), s.adoptPrices(r.Context(), models)); err != nil {
			s.log.Print(err)
		}
	}
	if out.Pace, err = s.paceFor(r.Context(), d.id); err != nil {
		return err
	}
	if len(in.Quota) > 0 {
		s.hooks.evaluate(r.Context(), false)
	}
	return reply(w, out)
}

// paceFor returns what one device is asked to do. Idle devices with the same account would all
// become curious at the same moment. So each waits longer than the ones before it, which gives
// it time to learn from a heartbeat that somebody has asked already.
func (s *Server) paceFor(ctx context.Context, device int64) (out api.Pace, err error) {
	p, err := s.pace(ctx)
	if err != nil {
		return out, err
	}
	out.Every, out.NoPoll = int64(p.Every)*60, p.Query == queryOff
	if p.Query != queryTimed {
		return out, nil
	}
	var before int64
	err = s.db.QueryRowContext(ctx, `SELECT count(DISTINCT d.id) FROM device_accounts mine JOIN device_accounts x ON x.account_id=mine.account_id AND x.device_id<mine.device_id AND x.current=1
		JOIN devices d ON d.id=x.device_id WHERE mine.device_id=? AND mine.current=1 AND d.token IS NOT NULL AND d.seen_at>?`, device, s.now().Unix()-away).Scan(&before)
	out.Idle = int64(max(p.Idle, p.Every))*60 + before*600
	return out, err
}

func validCall(c *api.Call, now int64) bool { return len(c.ID) == 32 && plausible(c, now) }

func plausible(c *api.Call, now int64) bool {
	for _, n := range []int64{c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Thinking} {
		if n < 0 || n > maxTokens {
			return false
		}
	}
	return c.TS > 1577836800 && c.TS < now+86400 && c.Thinking <= c.Output
}

// store writes one report. Repeated reports change nothing: a call is only counted
// the first time its id is seen for this owner, whichever device sends it.
func (s *Server) store(ctx context.Context, d *device, in *api.Report, out *api.Reply) (fresh []string, err error) {
	now := s.now().Unix()
	skew := int64(0) // a device clock that is off must not make old readings look new
	if in.SentAt > 0 && math.Abs(float64(now-in.SentAt)) > 30 {
		skew = now - in.SentAt
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE devices SET seen_at=?,version=?,agy=CASE WHEN ?<>'' THEN ? ELSE agy END,pending=?,problem=? WHERE id=?`,
			now, clip(in.Client.Version, 40), in.Client.Agy, clip(in.Client.Agy, 40), in.Pending, clip(in.Problem, 4000), d.id); err != nil {
			return err
		}
		accts := map[string]int64{"": acctNone, api.AcctAPIKey: acctByKey}
		if d.unknownTo.Valid {
			accts[""] = d.unknownTo.Int64
		}
		for _, a := range in.Accounts {
			if a.Current { // there can be several: T3 Code signs in separately
				if _, err := tx.Exec(`UPDATE device_accounts SET current=0 WHERE device_id=?`, d.id); err != nil {
					return err
				}
				break
			}
		}
		for _, a := range in.Accounts {
			if err := takeOver(tx, d.user, a); err != nil {
				return err
			}
			id, err := s.storeAccount(tx, d, a, now)
			if err != nil {
				return err
			}
			accts[a.Key] = id
		}
		var files bool // whether anything of this user came in files
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM imports WHERE user_id=? AND undone_at=0)`, d.user).Scan(&files); err != nil {
			return err
		}
		last := map[int64]int64{} // when each account was used, by what is new in this report
		for i := range in.Usage {
			c := &in.Usage[i]
			raw, err := hex.DecodeString(c.ID)
			if err != nil || !validCall(c, now) {
				s.log.Printf("设备 %d 上报了无效的用量，已忽略", d.id)
				continue
			}
			app := appCode(c.App)
			mark := app
			acct, known := accts[c.Acct]
			if known = known && c.Acct != ""; !known {
				acct, mark = accts[""], app+unattributed
			}
			res, err := tx.Exec(`INSERT OR IGNORE INTO seen VALUES(?,?,?)`, d.user, raw, mark)
			if err != nil {
				return err
			}
			model, name := canonical(clip(c.Model, 80), clip(c.Label, 80))
			ts := c.TS + skew
			if n, _ := res.RowsAffected(); n == 0 {
				if files {
					if err := outOfFiles(tx, d.user, raw); err != nil {
						return err
					}
				}
				if err := sortAgain(tx, d, raw, app, acct, known, model, c, ts, last); err != nil {
					return err
				}
				continue
			}
			if new, err := addModel(tx, model, name); err != nil {
				return err
			} else if new {
				fresh = append(fresh, model)
			}
			if err := addCall(tx, ts-ts%slot, d.id, acct, model, app, c); err != nil {
				return err
			}
			last[acct] = max(last[acct], ts)
		}
		for acct, at := range last {
			if acct <= 0 {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO last_call VALUES(?,?,?) ON CONFLICT DO UPDATE SET at=excluded.at WHERE excluded.at>at`, d.id, acct, min(at, now)); err != nil {
				return err
			}
		}
		if err := takeReadings(tx, d.id, accts, in.Quota, skew, now); err != nil {
			return err
		}
		for key, id := range accts {
			if id <= 0 || key == "" {
				continue
			}
			var at sql.NullInt64
			if err := tx.QueryRow(`SELECT max(at) FROM (SELECT at FROM quota WHERE account_id=?1 UNION ALL SELECT at FROM held WHERE account_id=?1 AND sure=1)`, id).Scan(&at); err != nil {
				return err
			}
			if at.Valid {
				out.QuotaAt[key] = at.Int64 - skew // in the device's own time
			}
		}
		return nil
	})
	return fresh, err
}

// addModel reports whether there is something new about a model.
func addModel(tx *sql.Tx, model, name string) (bool, error) {
	res, err := tx.Exec(`INSERT INTO models VALUES(?,?) ON CONFLICT(model) DO UPDATE SET name=excluded.name WHERE name=model AND excluded.name<>model`, model, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func addCall(tx *sql.Tx, t, device, acct int64, model string, app int, c *api.Call) error {
	_, err := tx.Exec(`INSERT INTO usage VALUES(?,?,?,?,?,?,1,?,?,?,?,?) ON CONFLICT DO UPDATE SET calls=calls+1, input=input+excluded.input,
		cache_read=cache_read+excluded.cache_read, cache_write=cache_write+excluded.cache_write, output=output+excluded.output, thinking=thinking+excluded.thinking`,
		t, device, acct, model, tierOf(c.Input+c.CacheRead+c.CacheWrite), app, c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Thinking)
	return err
}

// unattributed is added to the program of a call in the table of those seen, as long as the
// device has not said whose it is. It sends the call again when it knows.
const unattributed = 100

// sortAgain moves a call that was counted before the device could tell which program made it,
// or whose it was. If it does, it notes when the account was used.
func sortAgain(tx *sql.Tx, d *device, id []byte, app int, acct int64, known bool, model string, c *api.Call, ts int64, last map[int64]int64) error {
	var mark int
	if err := tx.QueryRow(`SELECT app FROM seen WHERE user_id=? AND id=?`, d.user, id).Scan(&mark); err != nil {
		return err
	}
	had, open := mark%unattributed, mark >= unattributed
	if had != 0 {
		app = had
	}
	if app == had && !(open && known) {
		return nil
	}
	from := acct // where it probably is
	if open {
		from = acctNone
	}
	// Clocks are compared with every report, so the call may have been put into the slot next
	// to this one. An administrator may have given it to another account since; it stays there.
	t, tier := ts-ts%slot, tierOf(c.Input+c.CacheRead+c.CacheWrite)
	var was, owner int64
	err := tx.QueryRow(`SELECT t,account_id FROM usage WHERE t BETWEEN ? AND ? AND device_id=? AND model=? AND tier=? AND app=? AND calls>0
		AND input>=? AND cache_read>=? AND cache_write>=? AND output>=? AND thinking>=? ORDER BY account_id<>?, abs(t-?) LIMIT 1`,
		t-slot, t+slot, d.id, model, tier, had, c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Thinking, from, t).Scan(&was, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // reported by another device, or deleted
	}
	if err != nil {
		return err
	}
	to := owner
	if open && known && owner == acctNone {
		to = acct
	}
	if to != owner || app != had {
		const row = ` WHERE t=? AND device_id=? AND account_id=? AND model=? AND tier=? AND app=?`
		if _, err := tx.Exec(`UPDATE usage SET calls=calls-1, input=input-?, cache_read=cache_read-?, cache_write=cache_write-?, output=output-?, thinking=thinking-?`+row,
			c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Thinking, was, d.id, owner, model, tier, had); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM usage`+row+` AND calls=0 AND input+cache_read+cache_write+output=0`, was, d.id, owner, model, tier, had); err != nil {
			return err
		}
		if err := addCall(tx, was, d.id, to, model, app, c); err != nil {
			return err
		}
		last[to] = max(last[to], ts)
	}
	if open && !known {
		app += unattributed
	}
	_, err = tx.Exec(`UPDATE seen SET app=? WHERE user_id=? AND id=?`, app, d.user, id)
	return err
}

// takeOver gives an account that is only known from files the key under which a device reports it.
func takeOver(tx *sql.Tx, user int64, a api.Account) error {
	var salt []byte
	err := tx.QueryRow(`SELECT salt FROM users WHERE id=?1 AND NOT EXISTS(SELECT 1 FROM accounts WHERE user_id=?1 AND key=?2)`, user, a.Key).Scan(&salt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE accounts SET key=? WHERE user_id=? AND key=?`, a.Key, user, offline.AccountKey(salt, clip(a.Email, 100), 0))
	return err
}

func (s *Server) storeAccount(tx *sql.Tx, d *device, a api.Account, now int64) (int64, error) {
	if len(a.Key) != 32 || !strings.Contains(a.Email, "***") {
		return 0, bad("账号信息格式错误") // an unmasked address must never be stored
	}
	plan := clip(a.Plan, 60)
	var id, pool int64
	var had string
	err := tx.QueryRow(`SELECT id,pool_id,plan FROM accounts WHERE user_id=? AND key=?`, d.user, a.Key).Scan(&id, &pool, &had)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := tx.Exec(`INSERT INTO pools(name,plan) VALUES(?,?)`, clip(a.Email, 60), guessPlan(plan))
		if err != nil {
			return 0, err
		}
		pool, _ = res.LastInsertId()
		res, err = tx.Exec(`INSERT INTO accounts(user_id,key,email,plan,pool_id,seen_at) VALUES(?,?,?,?,?,?)`, d.user, a.Key, clip(a.Email, 100), plan, pool, now)
		if err != nil {
			return 0, err
		}
		id, _ = res.LastInsertId()
	case err != nil:
		return 0, err
	case plan != "" && plan != had:
		if _, err := tx.Exec(`UPDATE accounts SET plan=? WHERE id=?`, plan, id); err != nil {
			return 0, err
		}
		if g := guessPlan(plan); g != "" { // never replaces a choice made by hand
			if _, err := tx.Exec(`UPDATE pools SET plan=? WHERE id=? AND plan=''`, g, pool); err != nil {
				return 0, err
			}
		}
	}
	if a.Current {
		if _, err := tx.Exec(`UPDATE accounts SET seen_at=? WHERE id=?`, now, id); err != nil {
			return 0, err
		}
	}
	_, err = tx.Exec(`INSERT INTO device_accounts VALUES(?,?,?,?) ON CONFLICT DO UPDATE SET current=excluded.current,
		seen_at=CASE WHEN excluded.current THEN excluded.seen_at ELSE seen_at END`, d.id, id, now, a.Current)
	return id, err
}
