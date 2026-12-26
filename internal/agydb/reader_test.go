package agydb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"agy-meter/internal/agydb/agydbtest"
)

var t0 = time.Date(2026, 12, 23, 11, 24, 58, 0, time.UTC)

func u(id string, in, cr, think, ans int64) agydbtest.Usage {
	return agydbtest.Usage{Enum: 1467, ID: id, Input: in, CacheRead: cr, Thinking: think, Answer: ans}
}

func list(dir string) string {
	es, _ := os.ReadDir(dir)
	var n []string
	for _, e := range es {
		i, _ := e.Info()
		n = append(n, fmt.Sprintf("%s:%d:%d", e.Name(), i.Size(), i.ModTime().UnixNano()))
	}
	sort.Strings(n)
	return strings.Join(n, " ")
}

func TestReadCountsEachCallOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a b#c%.db") // characters that matter in a URI
	d := agydbtest.Create(t, path)
	d.Turn(t0, "gemini-4-neon", "Gemini 4 Neon (High)", u("r1", 12998, 7013, 307, 211))
	d.Turn(t0.Add(time.Minute), "gemini-4-neon", "Gemini 4 Neon (High)", u("r2", 13988, 7023, 308, 212),
		agydbtest.Usage{ID: "r2-failed", Input: 50, Answer: 1}, agydbtest.Usage{})
	d.Compact(t0.Add(2*time.Minute), u("r3", 40718, 7293, 335, 239))
	d.Close()

	before := list(filepath.Dir(path))
	calls, note, err := NewReader().Read(path)
	if err != nil || note != "" {
		t.Fatal(err, note)
	}
	if after := list(filepath.Dir(path)); after != before {
		t.Errorf("reading left a trace:\n%s\n%s", before, after)
	}
	got := map[string]Call{}
	for _, c := range calls {
		got[c.ID] = c
	}
	if len(calls) != 4 || len(got) != 4 {
		t.Fatalf("want 4 distinct calls, got %+v", calls)
	}
	want := Call{ID: "r1", Time: t0, Model: "gemini-4-neon", Label: "Gemini 4 Neon (High)", Input: 12998, CacheRead: 7013, Output: 518, Thinking: 307}
	if c := got["r1"]; !c.Time.Equal(t0) || c.Input != want.Input || c.Output != want.Output || c.Thinking != want.Thinking || c.CacheRead != want.CacheRead || c.Model != want.Model || c.Label != want.Label {
		t.Errorf("r1 = %+v", c)
	}
	if c := got["r3"]; c.Model != "gemini-4-neon" || c.Output != 574 || !c.Time.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("compaction = %+v", c)
	}
	if got["r2-failed"].Input != 50 {
		t.Error("a failed attempt that consumed tokens is missing")
	}
	for _, c := range calls {
		if strings.Contains(fmt.Sprintf("%+v", c), "SECRET") {
			t.Error("conversation content leaked into", c)
		}
	}
}

func TestIncrementalAndRewind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	d := agydbtest.Create(t, path)
	defer d.Close() // stays open: the reader must cope with a live writer
	r := NewReader()
	ids := func() string {
		t.Helper()
		calls, _, err := r.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		var s []string
		for _, c := range calls {
			s = append(s, c.ID)
		}
		return strings.Join(s, ",")
	}
	d.Turn(t0, "m", "M", u("a", 100, 0, 1, 2))
	d.Turn(t0, "m", "M", u("b", 200, 0, 1, 2))
	if got := ids(); got != "a,b" {
		t.Fatal("first read:", got)
	}
	if got := ids(); got != "" {
		t.Fatal("unchanged rows were decoded again:", got)
	}
	d.Turn(t0, "m", "M", u("c", 300, 0, 1, 2))
	if got := ids(); got != "c" {
		t.Fatal("incremental read:", got)
	}
	d.Rewind(2)
	d.Turn(t0, "m", "M", u("d", 200, 0, 1, 2)) // same row number and size as b
	if got := ids(); got != "a,d" {
		t.Fatal("after rewind:", got)
	}
}

// What agy 1.6.3 leaves behind when a call does not end well. A user has also found rows
// without a usage, which only the step had.
func TestCallsThatEndBadly(t *testing.T) {
	d := agydbtest.Create(t, filepath.Join(t.TempDir(), "x.db"))
	defer d.Close()
	const model, label = "gemini-4-neon", "Gemini 4 Neon (High)"
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	nameless := u("", 700, 0, 10, 20)
	d.Bare(at(0), model, label, u("only in the step", 100, 10, 1, 2)) // of the first row, whose number is left out
	d.Turn(at(1), model, label, u("fine", 200, 20, 1, 2))
	d.Cut(at(2), model, label, u("cut", 300, 30, 1, 2))
	d.Turn(at(3), model, label, u("in the end", 400, 40, 1, 2), u("at first", 50, 5, 1, 2))
	d.Bare(at(4), model, label, u("only in the step as well", 500, 50, 1, 2), u("only in the step as well", 500, 50, 1, 2))
	d.Cut(at(5), model, label, nameless)
	d.Bare(at(6), model, label, agydbtest.Usage{ID: "nothing is known about this one"})
	d.Bare(at(6), model, label, agydbtest.Usage{ID: "only in the attempt"}, u("only in the attempt", 60, 6, 1, 2))
	d.Refuse(label, nameless.Enum)
	d.Compact(at(7), u("compaction", 600, 60, 1, 2))

	r := NewReader()
	read := func() string {
		t.Helper()
		calls, note, err := r.Read(d.Path)
		if err != nil || note != "" {
			t.Fatal(err, note)
		}
		var out []string
		for _, c := range calls {
			if strings.HasPrefix(c.ID, "x-") {
				c.ID = "without an id"
			}
			if c.Model != model || c.Label != label {
				t.Errorf("%s: %q, %q", c.ID, c.Model, c.Label)
			}
			out = append(out, fmt.Sprintf("%s/%d/%d/%d", c.ID, int(c.Time.Sub(t0).Minutes()), c.Input, c.Output))
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	const compaction, again = "compaction/7/600/3", " only in the attempt/6/60/3" // the collector knows them by now
	if got, want := read(), "at first/3/50/3 "+compaction+" cut/2/300/3 fine/1/200/3 in the end/3/400/3 only in the attempt/6/60/3 only in the step as well/4/500/3 only in the step/0/100/3 without an id/5/700/30"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	// The step may also be written after the row.
	d.Bare(at(8), model, label, agydbtest.Usage{})
	if got := read(); got != compaction+again {
		t.Error(got)
	}
	d.Note(at(8), u("late", 800, 80, 1, 2))
	if got := read(); got != compaction+" late/8/800/3"+again {
		t.Error(got)
	}
	if got := read(); got != compaction+again {
		t.Error("decoded again:", got)
	}
}

func TestFormatErrors(t *testing.T) {
	dir := t.TempDir()
	foreign := agydbtest.Create(t, filepath.Join(dir, "foreign.db"))
	foreign.Exec("DROP TABLE gen_metadata")
	foreign.Exec("DROP TABLE steps")
	foreign.Exec("CREATE TABLE conversation_summaries (a)")
	foreign.Close()
	if _, _, err := NewReader().Read(foreign.Path); !errors.Is(err, ErrForeign) {
		t.Error("foreign:", err)
	}
	drift := agydbtest.Create(t, filepath.Join(dir, "drift.db"))
	drift.Exec("ALTER TABLE gen_metadata RENAME COLUMN data TO payload")
	drift.Close()
	if _, _, err := NewReader().Read(drift.Path); !errors.Is(err, ErrFormat) {
		t.Error("drift:", err)
	}
	junk := agydbtest.Create(t, filepath.Join(dir, "junk.db"))
	junk.Exec("INSERT INTO gen_metadata (idx, data) VALUES (0, x'0affffff')")
	junk.Close()
	if _, _, err := NewReader().Read(junk.Path); !errors.Is(err, ErrFormat) {
		t.Error("junk:", err)
	}
	odd := agydbtest.Create(t, filepath.Join(dir, "odd.db"))
	odd.Turn(t0, "m", "M", agydbtest.Usage{ID: "z", Input: 5, Thinking: 10, Answer: 10, Output: 99})
	odd.Close()
	if c, note, err := NewReader().Read(odd.Path); err != nil || note == "" || c[0].Output != 99 {
		t.Error("mismatch must be counted by total and noted:", c, note, err)
	}
}

// TestRealDatabases checks a directory written by a real agy, when one is given:
// AGY_DB_DIR=... AGY_DB_WANT="calls input cache_read output thinking"
func TestRealDatabases(t *testing.T) {
	dir := os.Getenv("AGY_DB_DIR")
	if dir == "" {
		t.Skip("AGY_DB_DIR not set")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.db"))
	seen, r := map[string]Call{}, NewReader()
	before := list(dir)
	for _, f := range files {
		calls, note, err := r.Read(f)
		if err != nil {
			t.Fatal(f, err)
		}
		if note != "" {
			t.Log(f, note)
		}
		for _, c := range calls {
			seen[c.ID] = c
		}
	}
	if list(dir) != before {
		t.Error("reading left a trace")
	}
	var in, cr, out, th int64
	for _, c := range seen {
		if c.Time.Year() != 2026 || c.Model == "" {
			t.Errorf("suspicious call %+v", c)
		}
		in, cr, out, th = in+c.Input, cr+c.CacheRead, out+c.Output, th+c.Thinking
	}
	got := fmt.Sprintf("%d %d %d %d %d", len(seen), in, cr, out, th)
	t.Log(len(files), "databases:", got)
	if want := os.Getenv("AGY_DB_WANT"); want != "" && got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
