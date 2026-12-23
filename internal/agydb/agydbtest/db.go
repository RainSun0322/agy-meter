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
	d.Exec("INSERT INTO steps VALUES (?, 14, 3, ?, NULL)", d.step, msg(nil, 1, stamp(at)))
	d.step++
	d.Exec("INSERT INTO steps VALUES (?, 15, 3, ?, NULL)", d.step, msg(msg(nil, 1, stamp(at)), 9, u.encode()))
	chat := msg(nil, 1, []byte("SECRET system prompt"))
	chat = msg(chat, 2, msg(nil, 3, []byte("SECRET conversation text")))
	chat = msg(chat, 4, u.encode())
	for _, f := range failed {
		chat = msg(chat, 17, msg(msg(nil, 2, f.encode()), 3, []byte("Error 503")))
	}
	chat = msg(chat, 17, msg(nil, 2, u.encode())) // the successful attempt is listed too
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
	d.Exec("INSERT INTO steps VALUES (?, 23, 3, ?, NULL)", d.step, msg(msg(nil, 1, stamp(at)), 9, u.encode()))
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
