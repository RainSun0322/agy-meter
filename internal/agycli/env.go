package agycli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// System returns the variables that a new session of the user would start with, or nil where
// nobody can tell, which is everywhere but on Windows. Tests replace it.
var System = system

var before []string // what System returned last

// RefreshEnv takes over what has changed in the variables of the user and the system. Windows
// passes them on only to programs that are started afterwards. The client runs for weeks, and
// in the meantime agy gets installed, or a proxy set up.
func RefreshEnv() {
	now := System()
	if now == nil {
		return
	}
	if before == nil {
		before = now
	}
	set, gone := changes(os.Environ(), before, now)
	for k, v := range set {
		os.Setenv(k, v)
	}
	for _, k := range gone {
		os.Unsetenv(k)
	}
	before = now
}

// changes returns which variables to set and which to remove, so that a process with its own
// ones follows those of the system. What was set only for the process stays, and so do
// directories that only its PATH has, behind the others: the terminal that the process was
// started from may have been older than an installation.
func changes(own, was, is []string) (set map[string]string, gone []string) {
	mine, old, now := index(own), index(was), index(is)
	set = map[string]string{}
	for k, v := range now {
		have, ok := mine[k]
		switch {
		case strings.HasPrefix(k, "AGY_METER_"): // the client does not move while it runs
			continue
		case k == "PATH":
			v = joinPath(v, have, old[k])
		case ok && old[k] == v:
			continue
		}
		if !ok || v != have {
			set[k] = v
		}
	}
	for k, v := range old {
		if _, ok := now[k]; !ok && mine[k] == v && !strings.HasPrefix(k, "AGY_METER_") {
			gone = append(gone, k)
		}
	}
	return set, gone
}

// index sorts variables by name. Windows does not care about the case of names.
func index(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 { // cmd.exe has entries like "=C:=C:\dir"
			m[strings.ToUpper(kv[:i])] = kv[i+1:]
		}
	}
	return m
}

// joinPath returns the directories of the system, followed by those that only a process has.
func joinPath(system, own, was string) string {
	same := func(dir string) func(string) bool {
		return func(x string) bool { return strings.EqualFold(filepath.Clean(x), filepath.Clean(dir)) }
	}
	out, once := filepath.SplitList(system), filepath.SplitList(was)
	for _, dir := range filepath.SplitList(own) {
		if dir != "" && !slices.ContainsFunc(out, same(dir)) && !slices.ContainsFunc(once, same(dir)) {
			out = append(out, dir)
		}
	}
	return strings.Join(out, string(filepath.ListSeparator))
}
