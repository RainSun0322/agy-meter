package setup

import (
	"io"
	"os"
	"strings"
	"testing"

	"agy-meter/internal/agycli"
	"agy-meter/internal/client"
)

func TestAskWhatToDo(t *testing.T) {
	defer func(old func() *os.File) { openTerminal = old }(openTerminal)
	for typed, want := range map[string]string{
		"1\n":             client.AgyUpdate,
		"x\n 2 \n":        client.AgyPrivate,
		"3\n":             client.AgyLater,
		"\n":              client.AgyLater,
		"":                client.AgyLater, // the terminal went away
		"a\nb\nc\nd\ne\n": client.AgyLater,
	} {
		openTerminal = func() *os.File {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(w, typed)
			w.Close()
			return r
		}
		var out strings.Builder
		if got := ask(&out); got != want || !strings.Contains(out.String(), "单独下载一份") {
			t.Errorf("%q: %q\n%s", typed, got, out.String())
		}
	}
	openTerminal = func() *os.File { return nil }
	if got := ask(io.Discard); got != "" {
		t.Error("nobody was there to answer, but got", got)
	}
}

// The client may come first and agy later.
func TestNoAgyYet(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("AGY_METER_HOME", home)
	t.Setenv("PATH", home)
	defer func(old func() []string) { agycli.System = old }(agycli.System)
	agycli.System = func() []string { return nil }
	if err := new(client.Config).Save(); err != nil {
		t.Fatal(err)
	}
	for _, quiet := range []bool{true, false} {
		var out strings.Builder
		if err := Agy(t.Context(), "", quiet, &out); err != nil || !strings.Contains(out.String(), "还没有找到 agy") {
			t.Errorf("%v, %q", err, out.String())
		}
	}
}
