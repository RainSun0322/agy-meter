package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"agy-meter/internal/api"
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
	u := &Viewer{Group: v.Group, Scope: "own", Usage: true, Quota: true, Devices: true, Deploy: true, Limit: 3, Active: true}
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
	if !slices.Contains([]string{"own", "group", "groups", "all"}, u.Scope) {
		return bad("数据范围无效")
	}
	if u.Limit < 0 || u.Limit > 1000 {
		return bad("设备数上限需要在 0 到 1000 之间")
	}
	if u.Groups == nil {
		u.Groups = []int64{}
	}
	groups, _ := json.Marshal(u.Groups)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if id == 0 {
			if id, err = s.addUser(ctx, tx, u.Name, u.Group, false); err != nil {
				return err
			}
		}
		if err := must(tx.Exec(`UPDATE users SET username=?,group_id=?,scope=?,scope_groups=?,see_usage=?,see_quota=?,see_accounts=?,see_devices=?,can_deploy=?,device_limit=?,active=? WHERE id=? AND admin=0`,
			u.Name, u.Group, u.Scope, string(groups), u.Usage, u.Quota, u.Accounts, u.Devices, u.Deploy, u.Limit, u.Active, id)); err != nil {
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

// deployCode replaces the deploy code of a user and returns ready-made commands.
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
		return bad("该子用户没有部署权限")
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
	return reply(w, map[string]any{"code": code.String(), "expires_at": expires.Unix(), "user": u.Name,
		"unix":    "curl -fsSL " + base + "/install.sh | sh -s -- --token " + code.String(),
		"windows": "$env:AGY_METER_TOKEN='" + code.String() + "'; irm " + base + "/install.ps1 | iex"})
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
	Outdated bool     `json:"outdated,omitempty"`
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
}

type choice struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if !v.Devices {
		return errForbidden
	}
	ctx, now := r.Context(), s.now().Unix()
	cond, args := v.visible()
	rows, err := s.db.QueryContext(ctx, `SELECT d.id,d.name,d.os,d.arch,d.version,d.agy,o.username,coalesce(d.group_id,o.group_id),d.group_id IS NOT NULL,d.seen_at,d.token IS NOT NULL,d.pending,d.problem,
		coalesce((SELECT group_concat(account_id) FROM device_accounts WHERE device_id=d.id AND current=1),''),
		coalesce((SELECT sum(input+cache_read+cache_write+output) FROM usage WHERE device_id=d.id AND account_id=0),0),coalesce(d.unknown_to,0)
		FROM devices d JOIN users o ON o.id=d.user_id WHERE `+cond+` ORDER BY d.token IS NULL,d.id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	names := map[int64]string{}
	owned := map[string][]choice{}
	if v.Accounts {
		as, err := s.accounts(ctx, v)
		if err != nil {
			return err
		}
		for _, a := range as {
			names[a.ID] = a.Name
			owned[a.Owner] = append(owned[a.Owner], choice{a.ID, a.Name})
		}
	}
	out := []*deviceView{}
	for rows.Next() {
		d := new(deviceView)
		var current string
		if err := rows.Scan(&d.ID, &d.Name, &d.OS, &d.Arch, &d.Version, &d.Agy, &d.Owner, &d.Group, &d.OwnGroup, &d.Seen, &d.Active, &d.Pending, &d.Problem, &current, &d.Unknown, &d.Fallback); err != nil {
			return err
		}
		d.Online = d.Active && now-d.Seen < 15*60 // three missed heartbeats
		d.Outdated = d.Active && d.Version != "" && d.Version != api.Version
		var signedIn []string
		for _, id := range strings.Split(current, ",") {
			n, _ := strconv.ParseInt(id, 10, 64)
			if names[n] != "" {
				signedIn = append(signedIn, names[n])
			}
		}
		d.Account = strings.Join(signedIn, "、")
		if v.Admin {
			d.Accounts = owned[d.Owner]
		} else {
			d.Owner, d.Group, d.OwnGroup, d.Unknown, d.Fallback = "", 0, false, 0, 0
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return reply(w, out)
}

func (s *Server) accountList(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if !v.Accounts {
		return errForbidden
	}
	as, err := s.accounts(r.Context(), v)
	if err != nil {
		return err
	}
	pools, err := s.names(r.Context(), "pool")
	if err != nil {
		return err
	}
	type row struct {
		*account
		PoolName string `json:"pool_name"`
	}
	out := []row{}
	for _, a := range as {
		if !v.Devices {
			a.Device = nil
		}
		if !v.Admin {
			a.Owner = ""
		}
		out = append(out, row{a, pools[strconv.FormatInt(a.Pool, 10)]})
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
			if _, err := tx.Exec(`DELETE FROM usage WHERE device_id=? AND account_id=0`, id); err != nil {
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
		if err := must(tx.Exec(`DELETE FROM devices WHERE id=? AND token IS NULL`, id)); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM accounts WHERE id NOT IN (SELECT account_id FROM device_accounts) AND id NOT IN (SELECT account_id FROM usage)`); err != nil {
			return err
		}
		return removeEmptyPools(tx)
	})
	if err != nil {
		return err
	}
	return done(w)
}

func (s *Server) saveAccount(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct {
		Alias *string
		Pool  *int64 // 0 gives the account a pool of its own
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	id := pathID(r)
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if in.Alias != nil {
			alias := clip(*in.Alias, 40)
			if err := must(tx.Exec(`UPDATE accounts SET alias=? WHERE id=?`, alias, id)); err != nil {
				return err
			}
			if alias != "" { // a pool still named after its only account follows along
				if _, err := tx.Exec(`UPDATE pools SET name=? WHERE id=(SELECT pool_id FROM accounts WHERE id=?) AND name=(SELECT email FROM accounts WHERE id=?)`, alias, id, id); err != nil {
					return err
				}
			}
		}
		if in.Pool != nil {
			pool := *in.Pool
			if pool == 0 {
				res, err := tx.Exec(`INSERT INTO pools(name,plan) SELECT CASE WHEN alias<>'' THEN alias ELSE email END,'' FROM accounts WHERE id=?`, id)
				if err := must(res, err); err != nil {
					return err
				}
				pool, _ = res.LastInsertId()
			}
			if err := must(tx.Exec(`UPDATE accounts SET pool_id=? WHERE id=?`, pool, id)); err != nil {
				return err
			}
			return removeEmptyPools(tx)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return done(w)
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
