package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// rights say what may be seen of some part of the data. Usage whose account or device may not
// be named is summed up by user.
type rights struct {
	Usage    bool `json:"usage"`
	Quota    bool `json:"quota"`
	Accounts bool `json:"accounts"`
	Devices  bool `json:"devices"`
}

var everything = rights{true, true, true, true}

// each is every right on its own.
var each = []rights{{Usage: true}, {Quota: true}, {Accounts: true}, {Devices: true}}

func (r rights) covers(want rights) bool {
	return want != rights{} && (r.Usage || !want.Usage) && (r.Quota || !want.Quota) && (r.Accounts || !want.Accounts) && (r.Devices || !want.Devices)
}

func (r rights) with(o rights) rights {
	return rights{r.Usage || o.Usage, r.Quota || o.Quota, r.Accounts || o.Accounts, r.Devices || o.Devices}
}

// scopes are the parts of the data a sub-user can be let into, each with rights of its own.
// They overlap. Something may be seen if a single one of them allows all that it takes: usage
// seen as a member of the family does not get a device name because of a group.
type scopes struct {
	Own    rights           `json:"own"`    // the user's devices
	Family rights           `json:"family"` // other users' accounts that share a quota with an own one
	Group  rights           `json:"group"`  // devices in the group of the user
	Groups map[int64]rights `json:"groups"` // devices in other groups
	All    rights           `json:"all"`
}

// UnmarshalJSON replaces all of it, so that no right stays on record unnoticed.
func (s *scopes) UnmarshalJSON(b []byte) error {
	type plain scopes
	var p plain
	err := json.Unmarshal(b, &p)
	*s = scopes(p)
	return err
}

// others returns the rights in every part beyond the own devices. What is allowed for all of
// the data is allowed for each part.
func (s *scopes) others() []rights {
	out := []rights{s.All, s.Family.with(s.All), s.Group.with(s.All)}
	for _, r := range s.Groups {
		out = append(out, r.with(s.All))
	}
	return out
}

func allow(levels []rights, want rights) bool {
	return slices.ContainsFunc(levels, func(r rights) bool { return r.covers(want) })
}

// may reports whether there is any part in which someone has these rights.
func (v *Viewer) may(want rights) bool {
	return v.Scopes.Own.with(v.Scopes.All).covers(want) || allow(v.Scopes.others(), want)
}

// sight is what someone may see of the devices and accounts there are at the moment. It is the
// only place that decides about that.
type sight struct {
	admin    bool
	me       int64
	family   rights
	devices  map[int64]*seenDevice
	accounts map[int64]*account
	sorted   []*account // by id

	group, user int64 // the view is narrowed to one of them, or 0
}

type seenDevice struct {
	name   string
	user   int64
	owner  string // name of the user
	group  int64
	levels []rights // in every part that the device belongs to
}

type account struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Email  string   `json:"email"`
	Alias  string   `json:"alias"`
	Plan   string   `json:"plan"`
	Pool   int64    `json:"pool"`
	Owner  string   `json:"owner,omitempty"`
	Seen   int64    `json:"seen_at"`
	Device []string `json:"devices"`

	key  string
	user int64
	on   []int64 // devices it was signed in on
	kin  bool    // of another user, but shares a quota with an account of the viewer
}

func (s *Server) sight(ctx context.Context, v *Viewer) (*sight, error) {
	g := &sight{admin: v.Admin, me: v.ID, family: v.Scopes.Family.with(v.Scopes.All), devices: map[int64]*seenDevice{}, accounts: map[int64]*account{}, group: v.group, user: v.user}
	rows, err := s.db.QueryContext(ctx, `SELECT d.id,d.name,d.user_id,o.username,coalesce(d.group_id,o.group_id) FROM devices d JOIN users o ON o.id=d.user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		d := new(seenDevice)
		if err := rows.Scan(&id, &d.name, &d.user, &d.owner, &d.group); err != nil {
			return nil, err
		}
		g.devices[id], d.levels = d, []rights{v.Scopes.All}
		if d.user == v.ID {
			d.levels = append(d.levels, v.Scopes.Own.with(v.Scopes.All))
		}
		if d.group == v.Group {
			d.levels = append(d.levels, v.Scopes.Group.with(v.Scopes.All))
		}
		if r, ok := v.Scopes.Groups[d.group]; ok {
			d.levels = append(d.levels, r.with(v.Scopes.All))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT a.id,a.email,a.alias,a.plan,a.pool_id,a.seen_at,a.key,a.user_id,o.username,x.device_id FROM accounts a
		JOIN users o ON o.id=a.user_id JOIN device_accounts x ON x.account_id=a.id ORDER BY a.id,x.device_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	same, mine := map[string]int{}, map[int64]bool{}
	for rows.Next() {
		var device int64
		a := new(account)
		if err := rows.Scan(&a.ID, &a.Email, &a.Alias, &a.Plan, &a.Pool, &a.Seen, &a.key, &a.user, &a.Owner, &device); err != nil {
			return nil, err
		}
		if known := g.accounts[a.ID]; known != nil {
			known.on = append(known.on, device)
			continue
		}
		a.on = []int64{device}
		g.accounts[a.ID] = a
		g.sorted = append(g.sorted, a)
		same[a.Email]++
		if a.user == v.ID {
			mine[a.Pool] = true
		}
	}
	for _, a := range g.sorted {
		a.kin = mine[a.Pool] && a.user != v.ID
		switch {
		case a.Alias != "":
			a.Name = a.Alias
		case same[a.Email] > 1: // two addresses may look the same once masked
			a.Name = a.Email + " #" + a.key[:min(4, len(a.key))]
		default:
			a.Name = a.Email
		}
	}
	return g, rows.Err()
}

// whole is the same without being narrowed.
func (g *sight) whole() *sight {
	w := *g
	w.group, w.user = 0, 0
	return &w
}

// picked returns a device unless the view is narrowed to others.
func (g *sight) picked(id int64) *seenDevice {
	d := g.devices[id]
	if d == nil || g.group != 0 && g.group != d.group || g.user != 0 && g.user != d.user {
		return nil
	}
	return d
}

// cell reports whether what an account did on a device may be seen.
func (g *sight) cell(account, device int64, want rights) bool {
	d := g.picked(device)
	if d == nil || allow(d.levels, want) {
		return d != nil
	}
	a := g.accounts[account]
	return a != nil && a.kin && g.family.covers(want)
}

// account reports whether an account may be seen, on any device.
func (g *sight) account(id int64, want rights) bool {
	a := g.accounts[id]
	return a != nil && slices.ContainsFunc(a.on, func(device int64) bool { return g.cell(id, device, want) })
}

// device reports whether a device may be seen, for itself or because of an account on it.
func (g *sight) device(id int64, want rights) bool {
	d := g.picked(id)
	if d == nil || allow(d.levels, want) {
		return d != nil
	}
	return g.family.covers(want) && slices.ContainsFunc(g.sorted, func(a *account) bool { return a.kin && slices.Contains(a.on, id) })
}

// where limits a query over the usage table.
func (g *sight) where(want rights) (cond string, args []any) {
	if g.admin && g.group == 0 && g.user == 0 {
		return `1`, nil
	}
	devices, accounts := 0, 0
	for id := range g.devices {
		if d := g.picked(id); d != nil && allow(d.levels, want) {
			args = append(args, id)
			devices++
		}
	}
	for _, a := range g.sorted { // each is only used on devices of one user
		if a.kin && g.family.covers(want) && slices.ContainsFunc(a.on, func(id int64) bool { return g.picked(id) != nil }) {
			args = append(args, a.ID)
			accounts++
		}
	}
	return `(device_id IN (` + marks(devices) + `) OR account_id IN (` + marks(accounts) + `))`, args
}

// users lists of whom something may be seen with one of the given rights.
func (g *sight) users(wants ...rights) map[int64]string {
	out := map[int64]string{}
	for id, d := range g.devices {
		if slices.ContainsFunc(wants, func(want rights) bool { return g.device(id, want) }) {
			out[d.user] = d.owner
		}
	}
	return out
}

// poolNames returns what the pools are called. A pool is first named after an account. If the
// viewer must not know that one, it goes by an account they may know.
func (s *Server) poolNames(ctx context.Context, g *sight) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name FROM pools`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	if g = g.whole(); g.admin {
		return out, rows.Err()
	}
	for id, name := range out {
		known, hidden := "", false
		for _, a := range g.sorted {
			named := name == a.Email || name == a.Alias || strings.HasPrefix(a.Name, name+" #")
			if !g.account(a.ID, rights{Accounts: true}) {
				hidden = hidden || named // up to 0.2.5 a pool kept the name of an account that had left
				continue
			}
			if a.Pool != id {
				continue
			}
			if named {
				known = name
			} else if known == "" {
				known = a.Name
			}
		}
		if hidden && known == "" {
			known = fmt.Sprintf("额度池 %d", id)
		}
		if hidden {
			out[id] = known
		}
	}
	return out, rows.Err()
}
