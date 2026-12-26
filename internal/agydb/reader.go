// Package agydb reads token usage from Antigravity conversation databases.
//
// The layout is Google's internal format. Every field used here was confirmed by
// letting a real agy talk to a local endpoint that returned known token counts.
package agydb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Call struct {
	ID         string
	Time       time.Time
	Model      string
	Label      string
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64
	Thinking   int64
	Origin     int // which program started the conversation, 0 if unknown
}

// Numbers that agy gives to the programs that need telling apart by more than the directory.
const (
	OriginVSCode       = 22
	OriginVisualStudio = 23
)

var (
	// ErrForeign marks a database that is not a conversation at all.
	ErrForeign = errors.New("not a conversation database")
	// ErrFormat marks a conversation whose layout is no longer understood.
	ErrFormat = errors.New("unknown conversation format")
	// ErrChanged means the file was written to during a lock-free read.
	ErrChanged = errors.New("database changed while reading")
)

// compactionStep is the step type whose model call is missing from gen_metadata.
const compactionStep = 23

// Reader remembers which rows it has already decoded, because a single row can be
// tens of kilobytes and active conversations are read every few seconds.
type Reader struct{ files map[string]*fileState }

type fileState struct {
	sizes map[int64]int64      // gen_metadata.idx -> blob length
	names map[uint64][2]string // model enum -> id, label
}

func NewReader() *Reader { return &Reader{files: map[string]*fileState{}} }

// Forget drops the state of a file, so that the next Read decodes every row.
func (r *Reader) Forget(path string) { delete(r.files, path) }

// Stamp identifies the content of a database and its write-ahead log.
type Stamp struct{ Size, Mod, WalSize, WalMod int64 }

func StampOf(path string) (Stamp, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Stamp{}, err
	}
	s := Stamp{Size: st.Size(), Mod: st.ModTime().UnixNano()}
	if w, err := os.Stat(path + "-wal"); err == nil {
		s.WalSize, s.WalMod = w.Size(), w.ModTime().UnixNano()
	}
	return s, nil
}

func dsn(path string, live bool) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/... becomes file:///C:/...
	}
	u := url.URL{Scheme: "file", Path: p}
	if live {
		return u.String() + "?mode=ro&_pragma=busy_timeout(2000)"
	}
	// Opening a closed WAL database read-only would still create -wal and -shm
	// files next to it; immutable=1 leaves the directory untouched.
	return u.String() + "?mode=ro&immutable=1"
}

// Read returns the calls found in rows that were added or replaced since the last
// Read of the same path. The caller de-duplicates by ID. The string is a non-fatal
// remark about the data.
func (r *Reader) Read(path string) ([]Call, string, error) {
	before, err := StampOf(path)
	if err != nil {
		return nil, "", err
	}
	live := before.WalSize > 0
	db, err := sql.Open("sqlite", dsn(path, live))
	if err != nil {
		return nil, "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()

	if err := checkSchema(tx); err != nil {
		return nil, "", err
	}
	next := &fileState{sizes: map[int64]int64{}, names: map[uint64][2]string{}}
	calls, note, err := r.decode(tx, r.files[path], next)
	if err != nil {
		return nil, "", err
	}
	if !live {
		if after, err := StampOf(path); err != nil || after != before {
			return nil, "", ErrChanged
		}
	}
	for i := range calls {
		if calls[i].Time.IsZero() {
			calls[i].Time = time.Unix(0, before.Mod)
		}
	}
	r.files[path] = next
	return calls, note, nil
}

func checkSchema(tx *sql.Tx) error {
	has := func(table string, cols ...string) (n int, err error) {
		q := `SELECT count(*) FROM pragma_table_info(?) WHERE name IN ('` + strings.Join(cols, "','") + `')`
		err = tx.QueryRow(q, table).Scan(&n)
		return
	}
	gen, err := has("gen_metadata", "idx", "data")
	if err != nil {
		return err
	}
	steps, err := has("steps", "idx", "step_type", "metadata")
	if err != nil {
		return err
	}
	switch {
	case gen == 0 && steps == 0:
		return ErrForeign
	case gen != 2 || steps != 3:
		return fmt.Errorf("%w: expected columns are missing", ErrFormat)
	}
	return nil
}

func (r *Reader) decode(tx *sql.Tx, prev, next *fileState) ([]Call, string, error) {
	created := map[int64]time.Time{}
	noted := map[int64]step{} // by the row of the same call
	var compactions []step
	rows, err := tx.Query(`SELECT idx, step_type, metadata FROM steps`)
	if err != nil {
		return nil, "", err
	}
	for rows.Next() {
		var idx, typ int64
		var meta sql.RawBytes
		if err := rows.Scan(&idx, &typ, &meta); err != nil {
			rows.Close()
			return nil, "", err
		}
		s, err := parseStep(meta)
		if err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("%w: step %d: %v", ErrFormat, idx, err)
		}
		created[idx] = s.created
		switch {
		case s.usage.empty():
		case typ == compactionStep:
			compactions = append(compactions, s)
		default:
			noted[s.row] = s
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	// length() does not load the blob, so finding out what is new stays cheap.
	rows, err = tx.Query(`SELECT idx, coalesce(length(data), 0) FROM gen_metadata ORDER BY idx`)
	if err != nil {
		return nil, "", err
	}
	var order []int64
	for rows.Next() {
		var idx, n int64
		if err := rows.Scan(&idx, &n); err != nil {
			rows.Close()
			return nil, "", err
		}
		next.sizes[idx] = n
		order = append(order, idx)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if prev != nil {
		for idx := range prev.sizes {
			if _, ok := next.sizes[idx]; !ok {
				prev = nil // rewound: row numbers may have been reused
				break
			}
		}
	}
	if prev != nil {
		for k, v := range prev.names {
			next.names[k] = v
		}
	}

	origin := 0
	tx.QueryRow(`SELECT source FROM trajectory_meta`).Scan(&origin) // old conversations lack the table

	var calls []Call
	mismatched := 0
	add := func(u usage, id, model, label string, at time.Time) {
		if u.thinking+u.response > 0 && u.thinking+u.response != u.output {
			mismatched++
		}
		calls = append(calls, Call{ID: id, Time: at, Model: model, Label: label, Input: u.input, CacheRead: u.cacheRead,
			CacheWrite: u.cacheWrite, Output: u.output, Thinking: min(u.thinking, u.output), Origin: origin})
	}
	for _, idx := range order {
		if prev != nil {
			if n, ok := prev.sizes[idx]; ok && n == next.sizes[idx] {
				continue
			}
		}
		var data []byte
		if err := tx.QueryRow(`SELECT data FROM gen_metadata WHERE idx = ?`, idx).Scan(&data); err != nil {
			return nil, "", err
		}
		g, err := parseGeneration(data)
		if err != nil {
			return nil, "", fmt.Errorf("%w: generation %d: %v", ErrFormat, idx, err)
		}
		at := g.created
		if g.usage.empty() { // rarely, only the step has it, and that may come later
			if s, ok := noted[idx]; ok {
				g.usage, at = s.usage, s.created
			} else {
				delete(next.sizes, idx)
			}
		}
		// A call that failed before there was any answer has the name of the model, but not its id.
		if e := g.usage.enum; e != 0 && (g.model != "" || g.label != "" && next.names[e][0] == "") {
			next.names[e] = [2]string{g.model, g.label}
		}
		for _, s := range g.steps {
			if t := created[s]; !t.IsZero() {
				at = t
				break
			}
		}
		// The usage message appears again in the step and in the list of attempts, also when the
		// answer broke off. Only one copy is counted, plus attempts of their own that failed.
		if !g.usage.empty() {
			add(g.usage, identify(g.usage, g.exec, idx, 0), g.model, g.label, at)
		}
		for i, u := range g.retries {
			if g.usage.empty() || !u.same(g.usage) {
				add(u, identify(u, g.exec, idx, i+1), g.model, g.label, at)
			}
		}
	}
	for _, s := range compactions {
		n := next.names[s.usage.enum]
		if n[0] == "" {
			n[0] = "unknown"
		}
		add(s.usage, identify(s.usage, "compaction", s.created.UnixNano(), 0), n[0], n[1], s.created)
	}
	note := ""
	if mismatched > 0 {
		note = fmt.Sprintf("%d 条记录的输出不等于思考加可见输出，已按总输出计算", mismatched)
	}
	return calls, note, nil
}

// identify returns the response id, or a stable substitute when it is missing.
func identify(u usage, exec string, idx int64, attempt int) string {
	if u.id != "" {
		return u.id
	}
	h := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d|%d|%d|%d", exec, idx, attempt, u.input, u.cacheRead, u.output))
	return "x-" + hex.EncodeToString(h[:12])
}
