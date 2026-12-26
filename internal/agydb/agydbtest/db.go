// Package agydbtest writes conversation databases with the layout that agy 1.6.3
// was observed to write, so tests need neither agy nor recorded conversations.
package agydbtest

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

type Usage struct {
	Enum                                           uint64
	Input, CacheRead, CacheWrite, Thinking, Answer int64
	ID                                             string
	Output                                         int64 // defaults to Thinking+Answer
}

type DB struct {
	t    testing.TB
	db   *sql.DB
	Path string
	gen  int
	step int
}

func Create(t testing.TB, path string) *DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	d := &DB{t: t, db: db, Path: path}
	d.Exec("PRAGMA journal_mode=WAL")
	d.Exec("CREATE TABLE gen_metadata (idx integer, data blob, size integer NOT NULL DEFAULT 0, PRIMARY KEY (idx))")
	d.Exec("CREATE TABLE steps (idx integer, step_type integer NOT NULL DEFAULT 0, status integer NOT NULL DEFAULT 0, metadata blob, step_payload blob, PRIMARY KEY (idx))")
	return d
}

// StartedBy records which program started the conversation, as agy does.
func (d *DB) StartedBy(origin int) {
	d.Exec("CREATE TABLE trajectory_meta (trajectory_id text, cascade_id text, trajectory_type integer, source integer, PRIMARY KEY (trajectory_id))")
	d.Exec("INSERT INTO trajectory_meta VALUES ('t', 'c', 4, ?)", origin)
}

func (d *DB) Exec(q string, args ...any) {
	d.t.Helper()
	if _, err := d.db.Exec(q, args...); err != nil {
		d.t.Fatal(err)
	}
}

func (d *DB) Close() { d.db.Close() }

func msg(b []byte, f protowire.Number, sub []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, f, protowire.BytesType), sub)
}

func num(b []byte, f protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, f, protowire.VarintType), v)
}

func (u Usage) encode() []byte {
	out := u.Output
	if out == 0 {
		out = u.Thinking + u.Answer
	}
	b := num(nil, 1, u.Enum)
	for _, f := range []struct {
		n protowire.Number
		v int64
	}{{2, u.Input}, {3, out}, {4, u.CacheWrite}, {5, u.CacheRead}, {9, u.Thinking}, {10, u.Answer}} {
		if f.v != 0 {
			b = num(b, f.n, uint64(f.v))
		}
	}
	if u.ID != "" {
		b = msg(b, 7, []byte(u.ID))
		b = msg(b, 11, []byte(u.ID))
	}
	return b
}

func stamp(t time.Time) []byte {
	return num(num(nil, 1, uint64(t.Unix())), 2, uint64(t.Nanosecond()))
}

// Turn appends a user step, a model step and the generation row they share.
func (d *DB) Turn(at time.Time, model, label string, u Usage, failed ...Usage) {
	d.t.Helper()
	var tries []byte
	for _, f := range failed {
		tries = append(tries, attempt(f, "Error 503")...)
	}
	d.turn(at, model, label, u, u, append(tries, attempt(u, "")...)) // the successful one is listed too
}

// Cut appends a turn that was cancelled, or lost the connection, after the answer had begun.
func (d *DB) Cut(at time.Time, model, label string, u Usage) {
	d.t.Helper()
	d.turn(at, model, label, u, u, attempt(u, "context canceled"))
}

// Bare appends a turn whose usage is only noted in the step, or nowhere if there is none.
func (d *DB) Bare(at time.Time, model, label string, u Usage, failed ...Usage) {
	d.t.Helper()
	var tries []byte
	for _, f := range failed {
		tries = append(tries, attempt(f, "context canceled")...)
	}
	d.turn(at, model, label, Usage{ID: u.ID}, u, tries)
}

// Note writes a usage into the last step, which belongs to the last row.
func (d *DB) Note(at time.Time, u Usage) {
	d.t.Helper()
	d.Exec("UPDATE steps SET metadata=? WHERE idx=?", meta(at, u, d.step-1, d.gen-1), d.step-1)
}

// Refuse appends what is left of a call that failed before there was any answer.
func (d *DB) Refuse(label string, enum uint64) {
	d.t.Helper()
	u := Usage{Enum: enum}
	chat := msg(append(msg(nil, 4, u.encode()), attempt(u, "Error 400")...), 21, []byte(label))
	d.Exec("INSERT INTO gen_metadata (idx, data) VALUES (?, ?)", d.gen, msg(nil, 1, chat))
	d.gen++
}

func attempt(u Usage, failure string) []byte {
	b := msg(nil, 2, u.encode())
	if failure != "" {
		b = msg(b, 3, []byte(failure))
	}
	return msg(nil, 17, b)
}

// meta is what a step says about itself: when, how much, and in which row that is noted too.
func meta(at time.Time, u Usage, step, gen int) []byte {
	b := msg(nil, 1, stamp(at))
	if u != (Usage{}) {
		b = msg(b, 9, u.encode())
	}
	from := num(msg(nil, 1, []byte("trajectory")), 2, uint64(step))
	if gen > 0 {
		from = num(from, 3, uint64(gen))
	}
	return msg(b, 20, from)
}

func (d *DB) turn(at time.Time, model, label string, inRow, inStep Usage, tries []byte) {
	d.t.Helper()
	d.Exec("INSERT INTO steps VALUES (?, 14, 3, ?, NULL)", d.step, msg(nil, 1, stamp(at)))
	d.step++
	d.Exec("INSERT INTO steps VALUES (?, 15, 3, ?, NULL)", d.step, meta(at, inStep, d.step, d.gen))
	chat := msg(nil, 1, []byte("SECRET system prompt"))
	chat = msg(chat, 2, msg(nil, 3, []byte("SECRET conversation text")))
	if inRow != (Usage{}) {
		chat = msg(chat, 4, inRow.encode())
	}
	chat = append(chat, tries...)
	chat = msg(chat, 19, []byte(model))
	chat = msg(chat, 21, []byte(label))
	row := msg(nil, 2, protowire.AppendVarint(nil, uint64(d.step)))
	row = msg(row, 4, fmt.Appendf(nil, "exec-%s-%d", d.Path, d.step))
	row = msg(row, 1, chat)
	d.Exec("INSERT INTO gen_metadata (idx, data) VALUES (?, ?)", d.gen, row)
	d.step++
	d.gen++
}

// Compact appends the step written by /compact, which has no generation row.
func (d *DB) Compact(at time.Time, u Usage) {
	d.t.Helper()
	d.Exec("INSERT INTO steps VALUES (?, 23, 3, ?, NULL)", d.step, meta(at, u, d.step, d.gen)) // that row is yet to come
	d.step++
}

// Rewind drops the last n turns the way /rewind does: rows vanish, numbers are reused.
func (d *DB) Rewind(n int) {
	d.t.Helper()
	d.gen -= n
	d.step -= 2 * n
	d.Exec("DELETE FROM gen_metadata WHERE idx >= ?", d.gen)
	d.Exec("DELETE FROM steps WHERE idx >= ?", d.step)
}
