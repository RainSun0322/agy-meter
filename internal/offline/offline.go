// Package offline is the file in which a device hands over its usage without a connection. The
// offline program writes it, and an administrator gives it to the server.
//
// It is text, so that anybody can see what is in it: one line of JSON that says where it comes from,
// one for each call, and one that tells whether the file has arrived as it was written.
package offline

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"agy-meter/internal/api"
)

const (
	format = "agy-meter"
	schema = 1
	// MaxCalls is how many a file can have. That is about a year of heavy use.
	MaxCalls = 200_000
)

// Head is the first line. All times are Unix seconds.
type Head struct {
	Format string     `json:"format"`
	Schema int        `json:"schema"`
	MadeAt int64      `json:"made_at"`
	From   int64      `json:"from"` // of the usage in it
	To     int64      `json:"to"`
	Device string     `json:"device"`
	Client api.Client `json:"client"`
	// Accounts are numbered, as their keys take a salt that only the server has.
	Accounts []api.Account `json:"accounts,omitempty"`
	Quota    []api.Reading `json:"quota,omitempty"` // when the file was made
	Problem  string        `json:"problem,omitempty"`
}

// File has the calls with the ids that agy gave them.
type File struct {
	Head
	Usage []api.Call
	Sum   string // of all that, once it was written or read
}

type tail struct {
	Calls int    `json:"calls"`
	Sum   string `json:"sha256"` // of the lines before, without their ends
}

func (f *File) Write(w io.Writer) error {
	sum, out := sha256.New(), bufio.NewWriter(w)
	line := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		sum.Write(b)
		out.Write(b)
		return out.WriteByte('\n')
	}
	f.Format, f.Schema = format, schema
	if err := line(f.Head); err != nil {
		return err
	}
	for _, c := range f.Usage {
		if err := line(c); err != nil {
			return err
		}
	}
	f.Sum = hex.EncodeToString(sum.Sum(nil))
	if err := line(tail{len(f.Usage), f.Sum}); err != nil {
		return err
	}
	return out.Flush()
}

var (
	errForeign = errors.New("这不是 agy-meter 离线版导出的文件")
	errNewer   = errors.New("文件来自更新的离线版，请先升级服务端")
	errCut     = errors.New("文件不完整，请重新导出")
	errChanged = errors.New("文件的内容和导出时不一样，请重新导出")
	errMany    = errors.New("文件里的调用太多，请分几段导出")
)

// Read returns only what has arrived unchanged. Mail programs and editors may have replaced the ends
// of the lines, which does not matter.
func Read(r io.Reader) (*File, error) {
	f, sum, sc := new(File), sha256.New(), bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for first := true; sc.Scan(); {
		b := bytes.TrimSpace(bytes.TrimPrefix(sc.Bytes(), []byte("\xef\xbb\xbf")))
		if len(b) == 0 {
			continue
		}
		if first {
			if first = false; json.Unmarshal(b, &f.Head) != nil || f.Format != format {
				return nil, errForeign
			}
			if f.Schema > schema {
				return nil, errNewer
			}
			sum.Write(b)
			continue
		}
		var x struct {
			api.Call
			tail
		}
		if json.Unmarshal(b, &x) != nil {
			return nil, errChanged
		}
		if x.Sum != "" {
			if f.Sum = hex.EncodeToString(sum.Sum(nil)); x.Calls != len(f.Usage) || x.Sum != f.Sum {
				return nil, errChanged
			}
			return f, nil
		}
		if len(f.Usage) == MaxCalls {
			return nil, errMany
		}
		sum.Write(b)
		f.Usage = append(f.Usage, x.Call)
	}
	if f.Format == "" {
		return nil, errForeign
	}
	return nil, errCut
}

// CallID returns the id under which the server counts a call. It is the one that the ordinary client
// sends, so that a call counts once, whichever way it comes.
func CallID(salt []byte, id string) []byte { return hash(salt, "call|"+id) }

// AccountKey stands for an account of which only the masked address is known. n tells apart several
// that look the same.
func AccountKey(salt []byte, masked string, n int) string {
	return hex.EncodeToString(hash(salt, fmt.Sprintf("offline|%d|%s", n, masked)))
}

func hash(salt []byte, s string) []byte {
	m := hmac.New(sha256.New, salt)
	m.Write([]byte(s))
	return m.Sum(nil)[:16]
}
