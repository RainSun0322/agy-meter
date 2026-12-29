package server

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strings"
)

// filters narrow the usage down to some rows of other dimensions, such as one account on one
// device. They go by the rows that the viewer gets to see, so they tell nothing beyond those.
type filters struct {
	list   []*filter
	passed map[origin]bool
}

type filter struct {
	*axis
	only []string           // keys of the rows that are wanted, or none to take them all
	rows map[string]*option // every row there is
}

// option is a row that can be chosen in a filter.
type option struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Empty bool   `json:"empty,omitempty"` // the other filters leave nothing of it
}

// origin is all that filters look at.
type origin struct {
	who   [3]int64
	model string
}

// filters reads what a request asks for. The parameters are called like the dimensions.
// want is what it takes to see the usage at all.
func (s *Server) filters(ctx context.Context, g *sight, dims []string, want rights, form url.Values) (*filters, error) {
	f := &filters{passed: map[origin]bool{}}
	for _, d := range dimensions {
		if d.by == "user" || d.by == "group" {
			continue // the view as a whole is narrowed to these
		}
		if !slices.Contains(dims, d.by) {
			if form.Has(d.by) {
				return nil, errForbidden
			}
			continue
		}
		a, err := s.axis(ctx, g, d.by, want)
		if err != nil {
			return nil, err
		}
		f.list = append(f.list, &filter{a, form[d.by], map[string]*option{}})
	}
	return f, nil
}

// wanted reports whether the calls of a cell are.
func (f *filters) wanted(c cell) bool { return !slices.ContainsFunc(f.list, c.missed) }

// missed reports whether a filter leaves out a cell.
func (c cell) missed(x *filter) bool { return len(x.only) > 0 && !slices.Contains(x.only, x.key(c)) }

// places are the filters that only take an account and a device to decide.
func (f *filters) places() *filters {
	return &filters{list: slices.DeleteFunc(slices.Clone(f.list), func(x *filter) bool { return x.by == "app" || x.by == "model" }), passed: map[origin]bool{}}
}

// several reports whether they leave more than one account.
func (f *filters) several(g *sight, want rights) bool {
	n, spots := 0, f.places()
	for _, a := range g.sorted {
		if slices.ContainsFunc(a.on, func(device int64) bool {
			return g.cell(a.ID, device, want) && spots.wanted(cell{who: [3]int64{a.ID, device}})
		}) {
			n++
		}
	}
	return n > 1
}

// pass is like wanted, and takes the cell into account for what there is to choose from.
func (f *filters) pass(c cell) bool {
	at := origin{c.who, c.model}
	ok, known := f.passed[at]
	if known {
		return ok
	}
	keys, failed, last := make([]string, len(f.list)), 0, 0
	for i, x := range f.list {
		if keys[i] = x.key(c); len(x.only) > 0 && !slices.Contains(x.only, keys[i]) {
			failed, last = failed+1, i
		}
	}
	for i, x := range f.list {
		o := x.rows[keys[i]]
		if o == nil {
			o = &option{keys[i], x.name(keys[i]), true}
			x.rows[o.Key] = o
		}
		if failed == 0 || failed == 1 && last == i { // choosing it here would show something
			o.Empty = false
		}
	}
	f.passed[at] = failed == 0
	return failed == 0
}

// choices lists for each filter what there is to choose from.
func (f *filters) choices() map[string][]*option {
	out := map[string][]*option{}
	for _, x := range f.list {
		list := make([]*option, 0, len(x.rows))
		for _, o := range x.rows {
			list = append(list, o)
		}
		slices.SortFunc(list, func(a, b *option) int { return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Key, b.Key)) })
		out[x.by] = list
	}
	return out
}
