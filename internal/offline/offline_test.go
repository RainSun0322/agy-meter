package offline

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"agy-meter/internal/api"
)

func sample() *File {
	return &File{Head: Head{MadeAt: 300, From: 100, To: 200, Device: `PC <"1">`, Client: api.Client{Version: "1", OS: "linux", Arch: "amd64"},
		Accounts: []api.Account{{Key: "1", Email: "a***n@gmail.com", Current: true}}, Quota: []api.Reading{{Acct: "1", Bucket: "gemini-weekly", Remaining: .25, At: 300}}},
		Usage: []api.Call{{ID: "one", TS: 100, Acct: "1", Model: "m", Label: "模型 (High)", Input: 12, Output: 3}, {ID: "two", TS: 199, Model: "m", CacheRead: 7}}}
}

func text(t *testing.T, f *File) string {
	t.Helper()
	var b bytes.Buffer
	if err := f.Write(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestReadsWhatWasWritten(t *testing.T) {
	f := sample()
	s := text(t, f)
	for name, x := range map[string]string{"as it is": s, "from Windows": strings.ReplaceAll(s, "\n", "\r\n"), "with a mark": "\xef\xbb\xbf" + s,
		"without the last end": strings.TrimSpace(s), "with more space": "\n" + strings.ReplaceAll(s, "\n", " \n\n")} {
		if got, err := Read(strings.NewReader(x)); err != nil || !reflect.DeepEqual(got, f) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	empty := &File{Head: Head{MadeAt: 1}}
	if got, err := Read(strings.NewReader(text(t, empty))); err != nil || len(got.Usage) != 0 {
		t.Errorf("without calls: %+v, %v", got, err)
	}
}

func TestNoticesWhatHasChanged(t *testing.T) {
	s := text(t, sample())
	lines := strings.SplitAfter(s, "\n")
	for name, x := range map[string]struct {
		text string
		want error
	}{
		"another number":     {strings.Replace(s, `"input":12`, `"input":13`, 1), errChanged},
		"another account":    {strings.Replace(s, "a***n", "b***n", 1), errChanged},
		"a call less":        {lines[0] + lines[2] + lines[3], errChanged},
		"a call twice":       {lines[0] + lines[1] + lines[1] + lines[2] + lines[3], errChanged},
		"in another order":   {lines[0] + lines[2] + lines[1] + lines[3], errChanged},
		"half a line":        {s[:len(lines[0])+20], errChanged},
		"without the end":    {lines[0] + lines[1] + lines[2], errCut},
		"only the beginning": {lines[0], errCut},
		"nothing":            {"", errForeign},
		"something else":     {"PK\x03\x04", errForeign},
		"other JSON":         {`{"schema":1,"usage":[]}`, errForeign},
		"a later version":    {strings.Replace(s, `"schema":1`, `"schema":2`, 1), errNewer},
	} {
		if _, err := Read(strings.NewReader(x.text)); err != x.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}
