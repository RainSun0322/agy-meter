package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func done(w http.ResponseWriter) error { return reply(w, map[string]bool{"ok": true}) }

// must turns "nothing changed" into a 404.
func must(res sql.Result, err error) error {
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return bad("名称已存在")
		}
		if strings.Contains(err.Error(), "FOREIGN KEY") {
			return bad("引用的对象不存在，或仍在使用中")
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errMissing
	}
	return nil
}

/* ---------- groups and sub-users ---------- */

type group struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (s *Server) groups(ctx context.Context) ([]group, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name FROM groups ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []group{}
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Server) saveGroup(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct{ Name string }
	if err := decode(r, &in); err != nil {
		return err
	}
	name, err := cleanName(in.Name)
	if err != nil {
		return err
	}
	if id := pathID(r); id != 0 {
		if err := must(s.db.ExecContext(r.Context(), `UPDATE groups SET name=? WHERE id=?`, name, id)); err != nil {
			return err
		}
		return done(w)
	}
	if err := must(s.db.ExecContext(r.Context(), `INSERT INTO groups(name) VALUES(?)`, name)); err != nil {
		return err
	}
	return done(w)
}

func (s *Server) deleteGroup(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if err := must(s.db.ExecContext(r.Context(), `DELETE FROM groups WHERE id=?`, pathID(r))); err != nil {
		return err // still used by a user or device
	}
	return done(w)
}

type userView struct {
	*Viewer
	Created   int64 `json:"created_at"`
	LastLogin int64 `json:"last_login_at"`
	Ready     bool  `json:"has_password"`
	Used      int   `json:"devices"`
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request, _ *Viewer) error {
	rows, err := s.db.QueryContext(r.Context(), `SELECT `+viewerCols+`,created_at,last_login_at,password<>'',(SELECT count(*) FROM devices WHERE user_id=users.id AND token IS NOT NULL) FROM users ORDER BY admin DESC,id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []userView{}
	for rows.Next() {
		var u userView
		if u.Viewer, err = scanViewer(rows, &u.Created, &u.LastLogin, &u.Ready, &u.Used); err != nil {
			return err
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return reply(w, out)
}

// saveUser creates a sub-user or changes its group and permissions.
func (s *Server) saveUser(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	ctx, id := r.Context(), pathID(r)
	u := &Viewer{Group: v.Group, Scopes: scopes{Own: everything}, Deploy: true, Limit: 3, Active: true}
	if id != 0 {
		var err error
		if u, err = s.viewer(ctx, id); err != nil {
			return err
		}
		if u.Admin {
			return bad("管理员的权限不能修改")
		}
	}
	if err := decode(r, u); err != nil {
		return err
	}
	var err error
	if u.Name, err = cleanName(u.Name); err != nil {
		return err
	}
	if u.Limit < 0 || u.Limit > 1000 {
		return bad("设备数上限需要在 0 到 1000 之间")
	}
	known, err := s.groups(ctx)
	if err != nil {
		return err
	}
	maps.DeleteFunc(u.Scopes.Groups, func(id int64, r rights) bool { // the own group has rights of its own
		return r == rights{} || id == u.Group || !slices.ContainsFunc(known, func(g group) bool { return g.ID == id })
	})
	scopes, _ := json.Marshal(u.Scopes)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if id == 0 {
			if id, err = s.addUser(ctx, tx, u.Name, u.Group, false); err != nil {
				return err
			}
		}
		if err := must(tx.Exec(`UPDATE users SET username=?,group_id=?,scopes=?,can_deploy=?,device_limit=?,active=? WHERE id=? AND admin=0`,
			u.Name, u.Group, string(scopes), u.Deploy, u.Limit, u.Active, id)); err != nil {
			return err
		}
		if !u.Active {
			_, err := tx.Exec(`DELETE FROM sessions WHERE user_id=?`, id)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.log.Printf("管理员 %s 保存了子用户 %s", v.Name, u.Name)
	return reply(w, map[string]int64{"id": id})
}

// deleteUser removes a sub-user together with its devices and statistics.
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if err := must(tx.Exec(`DELETE FROM users WHERE id=? AND admin=0`, pathID(r))); err != nil {
			return err
		}
		return removeEmptyPools(tx)
	})
	if err != nil {
		return err
	}
	s.log.Printf("管理员 %s 删除了子用户 %d 及其数据", v.Name, pathID(r))
	return done(w)
}

func (s *Server) userLink(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if _, err := s.viewer(r.Context(), pathID(r)); err != nil {
		return err
	}
	token, err := s.newLink(r.Context(), pathID(r), false)
	if err != nil {
		return err
	}
	return reply(w, map[string]string{"url": s.base(r) + "/#link=" + token})
}

// deployCode replaces the deploy code of a user and returns ready-made commands. Everybody who may
// deploy can have one for devices of their own, administrators also for those of a sub-user.
func (s *Server) deployCode(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	id := pathID(r)
	if r.PathValue("id") == "" {
		id = v.ID
	}
	u, err := s.viewer(r.Context(), id)
	if err != nil {
		return err
	}
	if !u.Deploy {
		return &fail{http.StatusForbidden, "没有部署权限"}
	}
	b := make([]byte, 16)
	rand.Read(b)
	var code strings.Builder
	for i, x := range b {
		if i > 0 && i%4 == 0 {
			code.WriteByte('-')
		}
		code.WriteByte(codeAlphabet[int(x)%len(codeAlphabet)])
	}
	expires := s.now().Add(codeLife)
	err = s.tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM deploy_codes WHERE user_id=?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO deploy_codes VALUES(?,?,?)`, digest(normalizeCode(code.String())), id, expires.Unix())
		return err
	})
	if err != nil {
		return err
	}
	base := s.base(r)
	out := map[string]any{"code": code.String(), "expires_at": expires.Unix(), "user": u.Name,
		"unix":    "curl -fsSL " + base + "/install.sh | sh -s -- --token " + code.String(),
		"windows": "$env:AGY_METER_TOKEN='" + code.String() + "'; irm " + base + "/install.ps1 | iex",
		"offline": base + "/dl/agy-meter-offline-"}
	if !v.Admin {
		var used int
		if err := s.db.QueryRowContext(r.Context(), `SELECT count(*) FROM devices WHERE user_id=? AND token IS NOT NULL`, id).Scan(&used); err != nil {
			return err
		}
		out["devices"], out["limit"] = used, u.Limit
	}
	return reply(w, out)
}

func (s *Server) revokeCode(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM deploy_codes WHERE user_id=?`, pathID(r)); err != nil {
		return err
	}
	return done(w)
}

/* ---------- devices and accounts ---------- */

type deviceView struct {
	ID       int64    `json:"id"`
	Name     string   `json:"name"`
	OS       string   `json:"os"`
	Arch     string   `json:"arch"`
	Version  string   `json:"version"`
	Outdated bool     `json:"outdated,omitempty"` // this server has a newer client
	Agy      string   `json:"agy"`
	Owner    string   `json:"owner,omitempty"`
	Group    int64    `json:"group,omitempty"`
	OwnGroup bool     `json:"own_group,omitempty"` // set for this device, not inherited
	Seen     int64    `json:"seen_at"`
	Online   bool     `json:"online"`
	Active   bool     `json:"active"`
	Pending  int      `json:"pending"`
	Problem  string   `json:"problem,omitempty"`
	Account  string   `json:"account,omitempty"`
	Unknown  int64    `json:"unknown_tokens,omitempty"` // usage without a known account
	Fallback int64    `json:"unknown_to,omitempty"`     // account that such usage goes to
	Accounts []choice `json:"accounts,omitempty"`
	Usage    bool     `json:"usage"`                 // whether the viewer may see how much was used on it
	Imported int64    `json:"imported_at,omitempty"` // when the latest file from it was
}

type choice struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if !v.may(rights{Devices: true}) {
		return errForbidden
	}
	ctx, now := r.Context(), s.now().Unix()
	g, err := s.sight(ctx, v)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.id,d.name,d.os,d.arch,d.version,d.agy,o.username,coalesce(d.group_id,o.group_id),d.group_id IS NOT NULL,d.seen_at,d.token IS NOT NULL,d.pending,d.problem,
		coalesce((SELECT group_concat(account_id) FROM device_accounts WHERE device_id=d.id AND current=1),''),
		coalesce((SELECT sum(input+cache_read+cache_write+output) FROM usage WHERE device_id=d.id AND account_id=0),0),coalesce(d.unknown_to,0),
		coalesce((SELECT max(at) FROM imports WHERE device_id=d.id AND undone_at=0),0)
		FROM devices d JOIN users o ON o.id=d.user_id ORDER BY d.token IS NULL,d.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	several := len(g.users(rights{Devices: true})) > 1
	out := []*deviceView{}
	for rows.Next() {
		d := new(deviceView)
		var current string
		if err := rows.Scan(&d.ID, &d.Name, &d.OS, &d.Arch, &d.Version, &d.Agy, &d.Owner, &d.Group, &d.OwnGroup, &d.Seen, &d.Active, &d.Pending, &d.Problem, &current, &d.Unknown, &d.Fallback, &d.Imported); err != nil {
			return err
		}
		if !g.device(d.ID, rights{Devices: true}) {
			continue
		}
		d.Online = d.Active && now-d.Seen < away
		d.Outdated = d.Active && d.Version != "" && older(d.Version, offered())
		var signedIn []string
		for _, id := range strings.Split(current, ",") {
			if n, _ := strconv.ParseInt(id, 10, 64); g.accounts[n] != nil && g.cell(n, d.ID, rights{Devices: true, Accounts: true}) {
				signedIn = append(signedIn, g.accountName(n))
			}
		}
		d.Account = strings.Join(signedIn, "、")
		d.Usage = g.device(d.ID, rights{Devices: true, Usage: true})
		if v.Admin {
			for _, a := range g.sorted {
				if a.user == g.devices[d.ID].user {
					d.Accounts = append(d.Accounts, choice{a.ID, a.Name})
				}
			}
		} else {
			d.Group, d.OwnGroup, d.Unknown, d.Fallback = 0, false, 0, 0
			if !several {
				d.Owner = ""
			}
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return reply(w, out)
}

func (s *Server) accountList(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if !v.may(rights{Accounts: true}) {
		return errForbidden
	}
	g, err := s.sight(r.Context(), v)
	if err != nil {
		return err
	}
	pools, err := s.poolNames(r.Context(), g)
	if err != nil {
		return err
	}
	type row struct {
		*account
		PoolName string `json:"pool_name"`
		Usage    bool   `json:"usage"`
	}
	out := []row{}
	several := v.Admin || len(g.users(rights{Accounts: true})) > 1
	for _, a := range g.sorted {
		if !g.account(a.ID, rights{Accounts: true}) {
			continue
		}
		for _, d := range a.on {
			if g.cell(a.ID, d, rights{Accounts: true, Devices: true}) {
				a.Device = append(a.Device, g.devices[d].name)
			}
		}
		if !several {
			a.Owner = ""
		}
		out = append(out, row{a, pools[a.Pool], g.account(a.ID, rights{Accounts: true, Usage: true})})
	}
	return reply(w, out)
}

func (s *Server) saveDevice(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct {
		Name    *string
		Group   *int64 // 0 follows the owner again
		Unknown *int64 // account that unattributed usage belongs to; 0 for none from now on
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx, id := r.Context(), pathID(r)
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if in.Name != nil {
			name, err := cleanName(*in.Name)
			if err != nil {
				return err
			}
			if err := must(tx.Exec(`UPDATE devices SET name=? WHERE id=?`, name, id)); err != nil {
				return err
			}
		}
		if in.Group != nil {
			if err := must(tx.Exec(`UPDATE devices SET group_id=nullif(?,0) WHERE id=?`, *in.Group, id)); err != nil {
				return err
			}
		}
		if in.Unknown != nil && *in.Unknown == 0 {
			if err := must(tx.Exec(`UPDATE devices SET unknown_to=NULL WHERE id=?`, id)); err != nil {
				return err
			}
		} else if in.Unknown != nil {
			// The account has to belong to the owner of the device.
			if err := must(tx.Exec(`UPDATE devices SET unknown_to=? WHERE id=? AND EXISTS(SELECT 1 FROM accounts a WHERE a.id=? AND a.user_id=devices.user_id)`, *in.Unknown, id, *in.Unknown)); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO usage SELECT t,device_id,?,model,tier,app,calls,input,cache_read,cache_write,output,thinking FROM usage WHERE device_id=? AND account_id=0
				ON CONFLICT DO UPDATE SET calls=calls+excluded.calls, input=input+excluded.input, cache_read=cache_read+excluded.cache_read,
				cache_write=cache_write+excluded.cache_write, output=output+excluded.output, thinking=thinking+excluded.thinking`, *in.Unknown, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO last_call SELECT device_id,?,max(t) FROM usage WHERE device_id=? AND account_id=0 GROUP BY 1
				ON CONFLICT DO UPDATE SET at=excluded.at WHERE excluded.at>at`, *in.Unknown, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM usage WHERE device_id=? AND account_id=0`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE import_calls SET account_id=? WHERE account_id=0 AND import_id IN (SELECT id FROM imports WHERE device_id=?)`, *in.Unknown, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO device_accounts VALUES(?,?,0,0)`, id, *in.Unknown); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return done(w)
}

// deleteDevice first withdraws the token and keeps the statistics; a second time, on
// a device that is already off, it deletes those too.
func (s *Server) deleteDevice(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	id := pathID(r)
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if r.FormValue("data") != "1" {
			return must(tx.Exec(`UPDATE devices SET token=NULL WHERE id=?`, id))
		}
		if err := s.takeAllBack(tx, id); err != nil {
			return err
		}
		if err := must(tx.Exec(`DELETE FROM devices WHERE id=? AND token IS NULL`, id)); err != nil {
			return err
		}
		return forgetAccounts(tx)
	})
	if err != nil {
		return err
	}
	return done(w)
}

// forgetAccounts removes those that are on no device any more, and pools without any.
func forgetAccounts(tx *sql.Tx) error {
	const gone = `id NOT IN (SELECT account_id FROM device_accounts) AND id NOT IN (SELECT account_id FROM usage)`
	if err := renamePools(tx, gone); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM accounts WHERE ` + gone); err != nil {
		return err
	}
	return removeEmptyPools(tx)
}

func (s *Server) saveAccount(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct {
		Alias  *string
		Pool   *int64 // 0 gives the account a pool of its own
		Shares bool   // it does have the quota of its pool, although its readings differ
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	id := pathID(r)
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if in.Alias != nil {
			alias := clip(*in.Alias, 40)
			if _, err := tx.Exec(`UPDATE pools SET name=(SELECT iif(?<>'',?,email) FROM accounts WHERE id=?)
				WHERE EXISTS(SELECT 1 FROM accounts a WHERE a.id=? AND a.pool_id=pools.id AND pools.name IN (a.email,a.alias))`, alias, alias, id, id); err != nil {
				return err // a pool that is named after the account follows along
			}
			if err := must(tx.Exec(`UPDATE accounts SET alias=? WHERE id=?`, alias, id)); err != nil {
				return err
			}
		}
		if in.Pool != nil {
			var from int64
			if err := tx.QueryRow(`SELECT pool_id FROM accounts WHERE id=?`, id).Scan(&from); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			pool := *in.Pool
			if pool == 0 {
				res, err := tx.Exec(`INSERT INTO pools(name,plan) SELECT CASE WHEN alias<>'' THEN alias ELSE email END,'' FROM accounts WHERE id=?`, id)
				if err := must(res, err); err != nil {
					return err
				}
				pool, _ = res.LastInsertId()
			}
			if pool != from {
				if err := renamePools(tx, `id=?`, id); err != nil {
					return err
				}
			}
			if err := must(tx.Exec(`UPDATE accounts SET pool_id=? WHERE id=?`, pool, id)); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE quota SET reset_at=0 WHERE account_id=? AND remaining>=?`, id, whole); err != nil {
				return err // that was the end of a window of the pool that it leaves
			}
			if err := adopt(tx, id); err != nil {
				return err
			}
			return settle(tx, from, pool, *in.Pool == 0)
		}
		if in.Shares {
			return belong(tx, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return done(w)
}

/* ---------- pools, prices and settings ---------- */

func (s *Server) savePool(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct {
		Name   *string
		Plan   *string
		Units  float64
		Into   int64                         // merge into this pool
		Apart  int64                         // this pool and that one are independent
		Limits map[int64]map[string]*float64 // percent of the weekly quota, by user and bucket; null for none
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx, id := r.Context(), pathID(r)
	if in.Into != 0 {
		if err := s.mergePools(ctx, id, in.Into); err != nil {
			return err
		}
		return done(w)
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if in.Apart != 0 {
			return must(tx.Exec(`INSERT OR REPLACE INTO pool_pairs VALUES(?,?)`, min(id, in.Apart), max(id, in.Apart)))
		}
		if in.Name != nil {
			name, err := cleanName(*in.Name)
			if err != nil {
				return err
			}
			if err := must(tx.Exec(`UPDATE pools SET name=? WHERE id=?`, name, id)); err != nil {
				return err
			}
		}
		if in.Plan != nil {
			if _, known := planUnits[*in.Plan]; !known && *in.Plan != "custom" {
				return bad("未知的套餐")
			}
			if *in.Plan == "custom" && !(in.Units > 0 && in.Units <= 10000) {
				return bad("自定义份数需要大于 0")
			}
			if err := must(tx.Exec(`UPDATE pools SET plan=?,units=? WHERE id=?`, *in.Plan, in.Units, id)); err != nil {
				return err
			}
		}
		return setLimits(tx, id, in.Limits)
	})
	if err != nil {
		return err
	}
	return done(w)
}

// pace is how often devices report and ask agy for the quota. Times are in minutes.
type pace struct {
	Every int    `json:"report_every"` // between reports of new usage; 0 sends it at once
	Query string `json:"quota_query"`
	Idle  int    `json:"quota_idle"` // between queries while nothing is used, for queryTimed
}

const (
	queryTimed = "timed" // before a report of new usage, and now and then without any
	queryUsed  = "used"  // only before a report of new usage
	queryOff   = "off"
)

func (s *Server) pace(ctx context.Context) (p pace, err error) {
	p = pace{Query: queryTimed, Idle: 60}
	return p, setting(ctx, s.db, "pace", &p)
}

func (p pace) valid() error {
	const shortest, longest = 5, 24 * 60 // a query takes agy several seconds and 300 MB
	switch {
	case p.Every != 0 && (p.Every < shortest || p.Every > longest):
		return bad("上报间隔需要在 %d 到 %d 分钟之间", shortest, longest)
	case p.Idle < shortest || p.Idle > longest:
		return bad("空闲查询间隔需要在 %d 到 %d 分钟之间", shortest, longest)
	case p.Query != queryTimed && p.Query != queryUsed && p.Query != queryOff:
		return bad("未知的查询方式")
	}
	return nil
}

type settings struct {
	Base     map[string]float64  `json:"pro_base"`
	Units    multiples           `json:"plan_units"` // also those that were never changed
	Timezone string              `json:"timezone"`   // empty while following the server
	Zone     string              `json:"server_zone"`
	Feed     string              `json:"price_feed"`
	State    feedState           `json:"price_feed_state"`
	Buckets  []*gauge            `json:"buckets"`
	Estimate map[string]estimate `json:"estimates"`
	Public   string              `json:"public_url"`
	pace
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	ctx := r.Context()
	out := settings{Zone: s.now().In(time.Local).Format("UTC-07:00"), Public: s.base(r)}
	var err error
	if out.pace, err = s.pace(ctx); err != nil {
		return err
	}
	if out.Estimate, err = s.estimates(ctx); err != nil {
		return err
	}
	if out.Base, err = s.proBase(ctx); err != nil {
		return err
	}
	if err := errors.Join(setting(ctx, s.db, "timezone", &out.Timezone), setting(ctx, s.db, "price_feed", &out.Feed), setting(ctx, s.db, "price_feed_state", &out.State)); err != nil {
		return err
	}
	known := map[string]string{"gemini-5h": "5h", "gemini-weekly": "weekly", "3p-5h": "5h", "3p-weekly": "weekly"}
	rows, err := s.db.QueryContext(ctx, `SELECT bucket,win FROM buckets`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b, win string
		if err := rows.Scan(&b, &win); err != nil {
			return err
		}
		if win != "" {
			known[b] = win
		}
	}
	for b, win := range known {
		f, _, _ := strings.Cut(b, "-")
		out.Buckets = append(out.Buckets, &gauge{Bucket: b, Family: f, Window: win})
	}
	sort.Slice(out.Buckets, func(i, j int) bool { return gaugeOrder(out.Buckets[i]) < gaugeOrder(out.Buckets[j]) })
	set, err := s.multiples(ctx)
	if err != nil {
		return err
	}
	out.Units = multiples{}
	for _, plan := range otherPlans {
		out.Units[plan] = map[string]float64{}
		for _, b := range out.Buckets {
			if _, changed := set[plan][b.Bucket]; changed || planUnits[plan] > 0 {
				out.Units[plan][b.Bucket] = set.of(plan, b.Bucket)
			}
		}
	}
	return reply(w, out)
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	ctx := r.Context()
	old, err := s.pace(ctx)
	if err != nil {
		return err
	}
	in := struct {
		Base     map[string]float64             `json:"pro_base"`
		Units    map[string]map[string]*float64 `json:"plan_units"` // merged; null brings the usual one back
		Timezone *string                        `json:"timezone"`
		Feed     *string                        `json:"price_feed"`
		Factor   map[string]float64             `json:"quota_factor"`  // merged; 1 removes an entry
		Colours  map[string]string              `json:"model_colours"` // merged; empty for the usual one
		pace
	}{pace: old}
	if err := decode(r, &in); err != nil {
		return err
	}
	if len(in.Factor) > 0 {
		all, err := s.factors(ctx)
		if err != nil {
			return err
		}
		for m, x := range in.Factor {
			if !(x >= 0 && x <= 1000) || m == "" || len(m) > 80 {
				return bad("倍数需要在 0 到 1000 之间")
			}
			if all[m] = x; x == 1 {
				delete(all, m)
			}
		}
		if err := putSetting(ctx, s.db, "quota_factor", all); err != nil {
			return err
		}
	}
	if len(in.Colours) > 0 {
		all, err := s.colours(ctx)
		if err != nil {
			return err
		}
		for m, x := range in.Colours {
			if x = strings.ToLower(x); x != "" && !hexColour.MatchString(x) || m == "" || len(m) > 80 {
				return bad("颜色需要是 #2370cd 这样的格式")
			}
			if all.chosen[m] = x; x == "" {
				delete(all.chosen, m)
			}
		}
		if err := putSetting(ctx, s.db, "model_colours", all.chosen); err != nil {
			return err
		}
	}
	if in.pace != old {
		if err := in.pace.valid(); err != nil {
			return err
		}
		if err := putSetting(ctx, s.db, "pace", in.pace); err != nil {
			return err
		}
	}
	if in.Base != nil {
		for k, x := range in.Base {
			if !(x >= 0 && x <= 1e6) || len(k) > 60 {
				return bad("基准用量需要是不小于 0 的金额")
			}
			if x == 0 {
				delete(in.Base, k)
			}
		}
		if err := putSetting(ctx, s.db, "pro_base", in.Base); err != nil {
			return err
		}
	}
	if len(in.Units) > 0 {
		all, err := s.multiples(ctx)
		if err != nil {
			return err
		}
		for plan, buckets := range in.Units {
			if !slices.Contains(otherPlans, plan) {
				return bad("未知的套餐")
			}
			if all[plan] == nil {
				all[plan] = map[string]float64{}
			}
			for b, x := range buckets {
				switch {
				case b == "" || len(b) > 60 || x != nil && !(*x >= 0 && *x <= 10000):
					return bad("倍数需要在 0 到 10000 之间")
				case x == nil || *x == planUnits[plan]:
					delete(all[plan], b)
				default:
					all[plan][b] = *x
				}
			}
		}
		if err := putSetting(ctx, s.db, "plan_units", all); err != nil {
			return err
		}
	}
	if in.Timezone != nil {
		if _, err := time.LoadLocation(*in.Timezone); err != nil || *in.Timezone == "" {
			return bad("未知的时区，例如 Asia/Shanghai")
		}
		if err := putSetting(ctx, s.db, "timezone", *in.Timezone); err != nil {
			return err
		}
	}
	if in.Feed != nil {
		f := strings.TrimSpace(*in.Feed)
		if u, err := url.Parse(f); f != "" && (err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http")) {
			return bad("价格来源需要是一个网址")
		}
		if err := putSetting(ctx, s.db, "price_feed", f); err != nil {
			return err
		}
	}
	return done(w)
}

type priceView struct {
	Model  string    `json:"model"`
	Name   string    `json:"name"`
	Family string    `json:"family"`
	Used   bool      `json:"used"`
	Factor float64   `json:"factor"`           // how many times the price a call takes from the quota
	Now    *price    `json:"now"`              // nil when unknown
	Rows   []price   `json:"rows"`             // everything on record, including future changes
	Slot   int       `json:"slot,omitempty"`   // its colour in charts, once it was used
	Colour string    `json:"colour,omitempty"` // the one that was chosen instead
	IDs    []*idView `json:"ids,omitempty"`    // under which it was recorded, if not just its own
}

// idView sums up everything that was recorded under one id.
type idView struct {
	Key    string `json:"key"`
	Name   string `json:"name,omitempty"`
	Calls  int64  `json:"calls"`
	Tokens int64  `json:"tokens"`
	Last   int64  `json:"last"`
}

// idViews lists the ids on record by the model they are counted as.
func (s *Server) idViews(ctx context.Context) (map[string][]*idView, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.model,m.name,coalesce(u.calls,0),coalesce(u.tokens,0),coalesce(u.last,0) FROM models m
		LEFT JOIN (SELECT model,sum(calls) calls,sum(input+cache_read+cache_write+output) tokens,max(t) last FROM usage GROUP BY model) u ON u.model=m.model
		WHERE m.model<>'unknown' ORDER BY 4 DESC,1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]*idView{}
	for rows.Next() {
		x := new(idView)
		if err := rows.Scan(&x.Key, &x.Name, &x.Calls, &x.Tokens, &x.Last); err != nil {
			return nil, err
		}
		x.Name = label(x.Key, x.Name)
		m := s.mainModel(x.Key)
		out[m] = append(out[m], x)
	}
	return out, rows.Err()
}

// listPrices shows the models in use first, then the ones with a built-in price.
func (s *Server) listPrices(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	names, err := s.modelNames(r.Context())
	if err != nil {
		return err
	}
	ids, err := s.idViews(r.Context())
	if err != nil {
		return err
	}
	factor, err := s.factors(r.Context())
	if err != nil {
		return err
	}
	colours, err := s.colours(r.Context())
	if err != nil {
		return err
	}
	now := s.now().Unix()
	s.prices.RLock()
	all := map[string][]price{}
	for m, ps := range s.prices.rows {
		all[m] = slices.Clone(ps)
	}
	s.prices.RUnlock()
	out := []*priceView{}
	covered := map[string]bool{}
	add := func(model, name string, used bool) {
		p := &priceView{Model: model, Name: name, Family: family(model), Used: used, Factor: factor.of(model), Rows: []price{}, Slot: colours.slots[model], Colour: colours.chosen[model]}
		for _, a := range aliases(model) {
			if !covered[a] {
				p.Rows = append(p.Rows, all[a]...)
				covered[a] = true
			}
		}
		if x, ok := s.prices.at(model, now, 0); ok {
			p.Now = &x
		}
		out = append(out, p)
	}
	for m, list := range ids {
		n := names[m]
		if n == "" {
			n = pretty(m)
		}
		add(m, n, true)
		if len(list) > 1 || list[0].Key != m {
			out[len(out)-1].IDs = list
		}
	}
	for m := range all {
		if !covered[m] {
			add(m, pretty(m), false)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Used != b.Used {
			return a.Used
		}
		if a.Family != b.Family {
			return a.Family > b.Family
		}
		return a.Model < b.Model
	})
	return reply(w, out)
}

// savePrice sets the custom price of a model from a date on, or removes all of them.
func (s *Server) savePrice(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	in := struct {
		price
		Remove bool `json:"remove"`
	}{}
	if err := decode(r, &in); err != nil {
		return err
	}
	in.Model, in.Source = slug(in.Model), "custom"
	if in.Model == "" {
		return bad("缺少模型")
	}
	for _, x := range []float64{in.Input, in.CacheRead, in.CacheWrite, in.Output} {
		if !(x >= 0 && x <= 1e5) {
			return bad("单价需要是不小于 0 的数字")
		}
	}
	if in.Over != 0 && !slices.Contains(tierFloor[:], in.Over) {
		return bad("提示长度分级只支持 100000、200000 和 272000")
	}
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if in.Remove {
			_, err := tx.Exec(`DELETE FROM prices WHERE model=? AND source='custom'`, in.Model)
			return err
		}
		return putPrice(tx, in.price)
	})
	if err != nil {
		return err
	}
	if err := s.prices.reload(s.db); err != nil {
		return err
	}
	return done(w)
}

func (s *Server) refreshNow(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	st, err := s.refreshPrices(r.Context())
	if err != nil {
		return bad("更新失败，继续使用现有价格：%v", err)
	}
	return reply(w, st)
}
