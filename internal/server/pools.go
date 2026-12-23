package server

import (
	"context"
	"database/sql"
	"strings"
)

func guessPlan(text string) string {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "starter") || strings.Contains(t, "free"):
		return "free"
	case strings.Contains(t, "ultra") && strings.Contains(t, "20"):
		return "ultra20"
	case strings.Contains(t, "ultra") && strings.Contains(t, "5"):
		return "ultra5"
	case strings.Contains(t, "ultra"):
		return "" // which of the two has to be chosen by hand
	case strings.Contains(t, "pro"):
		return "pro"
	}
	return ""
}

func (s *Server) visibleDevices(ctx context.Context, v *Viewer) (map[int64]bool, error) {
	cond, args := v.visible()
	rows, err := s.db.QueryContext(ctx, `SELECT d.id FROM devices d JOIN users o ON o.id=d.user_id WHERE `+cond, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// removeEmptyPools drops pools that lost their last account.
func removeEmptyPools(q *sql.Tx) error {
	_, err := q.Exec(`DELETE FROM pools WHERE id NOT IN (SELECT pool_id FROM accounts)`)
	return err
}
