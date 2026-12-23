package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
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
		return must(tx.Exec(`DELETE FROM users WHERE id=? AND admin=0`, pathID(r)))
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
