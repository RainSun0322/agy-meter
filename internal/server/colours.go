package server

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"regexp"
	"slices"
)

// Every model has one colour, in all charts and for everybody. It gets that when it is seen first and
// keeps it, whatever else is used or shown. An administrator can choose another one.

// The colours of the style sheet have numbers, which are also their order in a bar: next to each other
// they can be told apart by everybody. The common models have usual ones. The others take what is left,
// in this order.
var (
	usualSlots = map[string]int{"gemini-4-helium": 1, "gemini-helium": 1, "gemini-4-neon": 2, "gemini-4-carbon": 3, "claude-opus-5-5": 4, "gemini-4-hydrogen": 5, "claude-sonnet-5-5": 6}
	otherSlots = []int{12, 10, 11, 7, 9, 8, 1, 2, 3, 4, 5, 6}
)

var hexColour = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// colours has those of the models: the number, and what an administrator has chosen instead.
type colours struct {
	slots  map[string]int
	chosen map[string]string
}

func (s *Server) colours(ctx context.Context) (colours, error) {
	c := colours{map[string]int{}, map[string]string{}}
	return c, cmp.Or(setting(ctx, s.db, "model_slots", &c.slots), setting(ctx, s.db, "model_colours", &c.chosen))
}

// assignColours decides for models that are new.
func (s *Server) assignColours(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		slots, open, last := map[string]int{}, []string{}, map[string]int64{}
		if err := setting(ctx, tx, "model_slots", &slots); err != nil {
			return err
		}
		each := func(query string, note func(model string, t int64)) error {
			rows, err := tx.Query(query)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var t int64
				if err := rows.Scan(&id, &t); err != nil {
					return err
				}
				note(s.mainModel(id), t)
			}
			return rows.Err()
		}
		if err := each(`SELECT model,0 FROM models WHERE model<>'unknown' ORDER BY rowid`, func(model string, _ int64) {
			if _, known := slots[model]; !known && !slices.Contains(open, model) {
				open = append(open, model)
			}
		}); err != nil || len(open) == 0 {
			return err
		}
		if err := each(`SELECT model,max(t) FROM usage GROUP BY 1`, func(model string, t int64) { last[model] = max(last[model], t) }); err != nil {
			return err
		}
		slices.SortStableFunc(open, func(a, b string) int { // the common ones first, then what is in use
			return cmp.Or(cmp.Compare(min(usualSlots[b], 1), min(usualSlots[a], 1)), cmp.Compare(last[b], last[a]))
		})
		for _, model := range open {
			slots[model] = freeSlot(slots, last, model)
		}
		return putSetting(ctx, tx, "model_slots", slots)
	})
}

// freeSlot returns the usual colour of a model, or the next one that no other has. When all of them are
// taken, it shares that of the model whose last use is the longest ago.
func freeSlot(slots map[string]int, last map[string]int64, model string) int {
	taken := map[int]int64{}
	for other, n := range slots {
		taken[n] = max(taken[n], last[other])
	}
	for _, n := range append([]int{usualSlots[model]}, otherSlots...) {
		if _, is := taken[n]; n > 0 && !is {
			return n
		}
	}
	return slices.MinFunc(slices.Sorted(maps.Keys(taken)), func(a, b int) int { return cmp.Compare(taken[a], taken[b]) })
}
