package server

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"slices"
	"time"
)

// spent is who used most of a pool: users if there are several to be seen, else accounts, or else
// models. All of them are divided by model.
type spent struct {
	id           int64
	name         string
	users        bool
	who, onModel *tally
	families     families
}

func (x *spent) add(c cell) {
	x.who.add(c)
	x.onModel.add(c)
	x.families.add(c, x.onModel.model)
}

func (x *spent) answer() map[string]any {
	t := x.onModel
	if x.users || len(x.who.rows) > 1 {
		t = x.who
	}
	out := t.answer()
	out["id"], out["name"], out["families"] = x.id, x.name, x.families
	return out
}

// families sums up usage by family of models, as each has a quota of its own.
type families map[string]*familySum

type familySum struct {
	sum
	Without []string `json:"without,omitempty"` // models that nobody knows a price for
}

func (x families) add(c cell, model *axis) {
	k := family(c.model)
	if x[k] == nil {
		x[k] = new(familySum)
	}
	x[k].add(c)
	name := model.name(c.model)
	if i, listed := slices.BinarySearch(x[k].Without, name); !c.priced && !listed {
		x[k].Without = slices.Insert(x[k].Without, i, name)
	}
}

// spendings is what the overview shows of the usage.
type spendings struct {
	Cycle    string           `json:"cycle,omitempty"` // empty for the last seven days
	Pools    []map[string]any `json:"pools"`
	Total    sum              `json:"total"`
	Families families         `json:"families"`
	Outside  []string         `json:"outside"` // whose usage belongs to no week that is known
}

// spending sums up the running week of each quota pool on its own. If nothing is known about the
// weeks, it is the last seven days of everything instead.
func (s *Server) spending(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	want := rights{Usage: true}
	if !v.may(want) {
		return errForbidden
	}
	ctx, now := r.Context(), s.now().In(s.location(r.Context()))
	g, err := s.sight(ctx, v)
	if err != nil {
		return err
	}
	if weekly := want.with(rights{Quota: true}); v.may(weekly) {
		all, err := s.frames(ctx, g, "weekly")
		if err != nil {
			return err
		}
		out, err := s.spentIn(ctx, g, weekly, now.Add(-(week+slot)*time.Second), now.Add(slot*time.Second), choose(all, (*frame).running))
		if err != nil {
			return err
		}
		if out.Total.Calls > 0 || len(out.Outside) == 0 {
			out.Cycle = "weekly"
			return reply(w, out)
		}
	}
	y, m, d := now.Date()
	out, err := s.spentIn(ctx, g, want, dayStart(y, m, d-6, now.Location()), dayStart(y, m, d+1, now.Location()), nil)
	if err != nil {
		return err
	}
	return reply(w, out)
}

// spentIn sums up what was used of each pool in its week, or all there is if there are no weeks.
func (s *Server) spentIn(ctx context.Context, g *sight, want rights, from, to time.Time, weeks cycles) (*spendings, error) {
	model, err := s.axis(ctx, g, "model", want)
	if err != nil {
		return nil, err
	}
	account, err := s.axis(ctx, g, "account", want)
	if err != nil {
		return nil, err
	}
	user, err := s.axis(ctx, g, "user", want)
	if err != nil {
		return nil, err
	}
	who, several := account, len(g.users(want)) > 1
	if several {
		who = user
	}
	out, pools, outside := &spendings{Pools: []map[string]any{}, Families: families{}}, map[int64]*spent{}, map[string]bool{}
	pool := func(id int64, name string) *spent {
		if pools[id] == nil {
			pools[id] = &spent{id, name, several, newTally(who, model, model), newTally(model, model, model), families{}}
		}
		return pools[id]
	}
	for k, c := range weeks { // also those that were not used yet
		if g.account(k.id, want) {
			pool(c.pool, c.Pool)
		}
	}
	err = s.cells(ctx, g, want, from.Unix(), to.Unix(), weeks, "0", nil, func(c cell) {
		switch {
		case weeks == nil:
			pool(0, "").add(c)
		case c.cycle == nil:
			outside[account.name(account.key(c))] = true
			return
		default:
			pool(c.cycle.pool, c.cycle.Pool).add(c)
		}
		out.Total.add(c)
		out.Families.add(c, model)
	})
	if err != nil {
		return nil, err
	}
	for _, p := range slices.SortedFunc(maps.Values(pools), func(a, b *spent) int { return cmp.Compare(a.id, b.id) }) {
		out.Pools = append(out.Pools, p.answer())
	}
	out.Outside = inside(outside)
	return out, nil
}
