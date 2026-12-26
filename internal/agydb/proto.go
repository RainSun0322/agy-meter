package agydb

import (
	"fmt"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// each walks the fields of one protobuf message, one level deep. Varints arrive in
// v, length-delimited values in b; other wire types are skipped.
func each(msg []byte, fn func(num protowire.Number, v uint64, b []byte)) error {
	for len(msg) > 0 {
		num, typ, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return protowire.ParseError(n)
		}
		msg = msg[n:]
		switch typ {
		case protowire.VarintType:
			v, n := protowire.ConsumeVarint(msg)
			if n < 0 {
				return protowire.ParseError(n)
			}
			fn(num, v, nil)
			msg = msg[n:]
		case protowire.BytesType:
			b, n := protowire.ConsumeBytes(msg)
			if n < 0 {
				return protowire.ParseError(n)
			}
			fn(num, 0, b)
			msg = msg[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, msg)
			if n < 0 {
				return protowire.ParseError(n)
			}
			msg = msg[n:]
		}
	}
	return nil
}

// usage is exa.codeium_common_pb.ModelUsageStats.
type usage struct {
	enum                                 uint64
	input, output, cacheWrite, cacheRead int64
	thinking, response                   int64
	id                                   string
}

func (u usage) empty() bool {
	return u.input == 0 && u.output == 0 && u.cacheRead == 0 && u.cacheWrite == 0
}

// same reports whether two copies stand for one call.
func (u usage) same(o usage) bool {
	if u.id != "" && o.id != "" {
		return u.id == o.id
	}
	u.id, o.id = "", ""
	return u == o
}

// maxTokens is far above any real call; a larger number means the layout changed.
const maxTokens = 1 << 32

func parseUsage(b []byte) (usage, error) {
	var u usage
	var bad bool
	num := func(v uint64) int64 {
		if v > maxTokens {
			bad = true
		}
		return int64(v)
	}
	err := each(b, func(f protowire.Number, v uint64, b []byte) {
		switch f {
		case 1:
			u.enum = v
		case 2:
			u.input = num(v)
		case 3:
			u.output = num(v)
		case 4:
			u.cacheWrite = num(v)
		case 5:
			u.cacheRead = num(v)
		case 9:
			u.thinking = num(v)
		case 10:
			u.response = num(v)
		case 11:
			u.id = string(b)
		}
	})
	if err == nil && bad {
		err = fmt.Errorf("token count out of range")
	}
	return u, err
}

func parseTime(b []byte) time.Time {
	var sec, nsec int64
	if each(b, func(f protowire.Number, v uint64, _ []byte) {
		switch f {
		case 1:
			sec = int64(v)
		case 2:
			nsec = int64(v)
		}
	}) != nil || sec <= 0 || sec > 1<<33 {
		return time.Time{}
	}
	return time.Unix(sec, nsec)
}

// generation is one row of gen_metadata. Only the listed fields are read: the same
// blob also carries the system prompt and the conversation, which never leave here.
type generation struct {
	usage   usage
	retries []usage // failed attempts that still consumed tokens
	model   string
	label   string
	exec    string
	steps   []int64
	created time.Time
}

func parseGeneration(b []byte) (generation, error) {
	var g generation
	var inner error
	keep := func(err error) {
		if err != nil && inner == nil {
			inner = err
		}
	}
	err := each(b, func(f protowire.Number, v uint64, b []byte) {
		switch f {
		case 1:
			keep(each(b, func(f protowire.Number, _ uint64, b []byte) {
				var err error
				switch f {
				case 4:
					g.usage, err = parseUsage(b)
				case 9:
					err = each(b, func(f protowire.Number, _ uint64, b []byte) {
						if f == 4 {
							g.created = parseTime(b)
						}
					})
				case 17:
					var u usage
					var failed bool
					err = each(b, func(f protowire.Number, _ uint64, b []byte) {
						switch f {
						case 2:
							var e error
							u, e = parseUsage(b)
							keep(e)
						case 3:
							failed = len(b) > 0
						}
					})
					if failed && !u.empty() {
						g.retries = append(g.retries, u)
					}
				case 19:
					g.model = string(b)
				case 21:
					g.label = string(b)
				}
				keep(err)
			}))
		case 2:
			if b == nil {
				g.steps = append(g.steps, int64(v))
				return
			}
			for len(b) > 0 {
				v, n := protowire.ConsumeVarint(b)
				if n < 0 {
					keep(protowire.ParseError(n))
					return
				}
				g.steps = append(g.steps, int64(v))
				b = b[n:]
			}
		case 4:
			g.exec = string(b)
		}
	})
	if err == nil {
		err = inner
	}
	return g, err
}

// step is what is needed from steps.metadata.
type step struct {
	created time.Time
	row     int64 // of gen_metadata, where the call is noted as well; -1 if unknown
	usage   usage
}

func parseStep(b []byte) (step, error) {
	s := step{row: -1}
	var inner error
	err := each(b, func(f protowire.Number, _ uint64, b []byte) {
		switch f {
		case 1:
			s.created = parseTime(b)
		case 9:
			s.usage, inner = parseUsage(b)
		case 20:
			s.row = 0 // which is left out
			if each(b, func(f protowire.Number, v uint64, _ []byte) {
				if f == 3 {
					s.row = int64(v)
				}
			}) != nil {
				s.row = -1
			}
		}
	})
	if err == nil {
		err = inner
	}
	return s, err
}
