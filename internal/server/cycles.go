package server

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
)

// cycle is a quota window that is running. Every pool has windows of its own, and separate ones
// for each family of models.
type cycle struct {
	Pool   string `json:"pool"`
	Family string `json:"family"`
	From   string `json:"from"`         // local times, like those of the charts
	To     string `json:"to,omitempty"` // not known before the next reading

	from, to int64
}

// start is when the first usage slot of the cycle begins.
func (c *cycle) start() int64 { return c.from - c.from%slot }

// spender is what a cycle belongs to.
type spender struct {
	account int64
	family  string
}

type cycles map[spender]*cycle

// running finds the cycles of all accounts whose windows have one length, such as "5h".
func (s *Server) running(ctx context.Context, g *sight, window string) (cycles, error) {
	pools, err := s.loadPools(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.poolNames(ctx, g)
	if err != nil {
		return nil, err
	}
	out := cycles{}
	for _, p := range pools {
		for _, x := range p.Gauges {
			if x.Window != window || x.From == 0 {
				continue
			}
			c := &cycle{Pool: names[p.ID], Family: x.Family, from: x.From, to: x.ResetAt}
			for _, a := range g.sorted {
				if a.Pool == p.ID {
					out[spender{a.ID, x.Family}] = c
				}
			}
		}
	}
	return out, nil
}

// inOrder sorts cycles and fills in their times.
func inOrder(used map[*cycle]bool, loc *time.Location) []*cycle {
	out := []*cycle{}
	for x := range used {
		if x.From = time.Unix(x.from, 0).In(loc).Format("1/2 15:04"); x.to > 0 {
			x.To = time.Unix(x.to, 0).In(loc).Format("1/2 15:04")
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b *cycle) int {
		return cmp.Or(strings.Compare(a.Pool, b.Pool), cmp.Compare(a.from, b.from), strings.Compare(a.Family, b.Family))
	})
	return out
}
