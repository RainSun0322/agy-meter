package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/agydb"
	"agy-meter/internal/api"
)

// home is a data directory of agy with a sign-in of its own: the CLI has one, the App and the
// IDE have another, and T3 Code keeps one for each of its Antigravity instances. On some
// systems they share a sign-in all the same, which only agy itself can tell.
type home struct {
	id   string   // "" for the CLI; only used in the local ledger
	name string   // for messages
	dirs []string // where conversations are
	*asker

	asked    time.Time // when agy was last asked who is signed in
	vacant   time.Time // when nobody was signed in for certain, or the directory did not exist
	changed  time.Time // when a conversation last changed
	pollNext time.Time // no question about the quota before
	failed   int       // questions about it in a row that got no answer
	apiKey   bool
	note     string // why the account is unknown, if agy could not tell
	out      string // why nobody is signed in, if agy said so
	stale    bool   // only a newer agy could tell
}

// asker puts questions about one data directory to whatever agy there is on this machine.
// The CLI does not have to be installed: the IDE and T3 Code bring their own, and where all
// of them are too old, the client gets one (see spare).
type asker struct {
	owner    func() string   // the program that writes the directory, or ""
	programs func() []string // the owner's comes first
	log      string
	flags    []string
	env      []string
	apart    []string     // where the App keeps a sign-in that agy cannot see
	silent   *atomic.Bool // set while agy must not be asked for the quota

	mu     sync.Mutex
	last   string // the program that knew the account
	probed time.Time
	nobody bool
}

var (
	errNoAgy = errors.New("没有找到 agy 程序")
	errApart = errors.New("应用把登录存在单独的文件里，agy 查询不到")
)

func (a *asker) with(path string) agycli.CLI {
	return agycli.CLI{Path: path, Log: a.log, Flags: a.flags, Env: a.env}
}

// account returns the address of who is signed in.
func (a *asker) account(ctx context.Context) (string, error) {
	paths := a.programs()
	if len(paths) == 0 {
		return "", errNoAgy
	}
	var old error
	for _, p := range paths {
		email, err := a.with(p).Account(ctx)
		if errors.As(err, new(agycli.TooOld)) {
			old = err
			continue
		}
		a.mu.Lock()
		a.last = p
		a.mu.Unlock()
		if errors.Is(err, agycli.ErrSignedOut) && slices.ContainsFunc(a.apart, exists) {
			err = errApart
		}
		return email, err
	}
	if paths[0] != a.owner() || a.silent != nil && a.silent.Load() {
		return "", old
	}
	// An old agy can tell at least whether anybody signed in with itself, when it is asked for
	// the quota. That takes longer.
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Since(a.probed) > time.Hour {
		a.probed = time.Now()
		_, err := a.with(paths[0]).Usage(ctx)
		a.nobody = errors.Is(err, agycli.ErrSignedOut)
	}
	if a.nobody {
		return "", agycli.SignedOut{}
	}
	return "", old
}

func (a *asker) usage(ctx context.Context) (rs []api.Reading, err error) {
	a.mu.Lock()
	last := a.last
	a.mu.Unlock()
	paths := a.programs()
	if slices.Contains(paths, last) { // others may not be able to read this sign-in
		paths = []string{last}
	}
	err = errNoAgy
	for _, p := range paths {
		if rs, err = a.with(p).Usage(ctx); !errors.As(err, new(agycli.TooOld)) {
			break
		}
	}
	return rs, err
}

// appOf names the program a conversation belongs to. Mostly the directory tells; the
// extensions for VS Code and Visual Studio share that of the App.
func (h *home) appOf(origin int) string {
	switch {
	case strings.HasPrefix(h.id, "t3/"):
		return api.AppT3
	case h.id == "antigravity-acp":
		return api.AppACP
	case h.id == "antigravity-ide":
		return api.AppIDE
	case origin == agydb.OriginVSCode:
		return api.AppVSCode
	case origin == agydb.OriginVisualStudio:
		return api.AppVS
	case h.id == "antigravity":
		return api.AppDesk
	}
	return api.AppCLI
}

func geminiDir() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".gemini")
}

func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }
func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// findHomes lists the data directories that exist now; that of the CLI comes first and is
// always there.
func findHomes(cfg *Config, log string) []*home {
	base := cfg.T3Home
	if base == "" {
		h, _ := os.UserHomeDir()
		base = filepath.Join(h, ".t3")
	}
	cli, t3 := func() string { return agycli.Find(cfg.Agy) }, func() string { return t3Agy(base) }
	ask := func(order ...func() string) *asker {
		return &asker{log: log, owner: order[0], programs: func() (out []string) {
			for _, f := range append(order, spareAgy) {
				if p := f(); p != "" && !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
			return
		}}
	}

	out := []*home{{name: "终端", dirs: append([]string{filepath.Join(geminiDir(), "antigravity-cli", "conversations")}, cfg.Roots...),
		asker: ask(cli, agycli.Bundled, t3)}}
	for _, app := range [][2]string{{"antigravity", "App、IDE"}, {"antigravity-ide", "IDE"}, {"antigravity-acp", "其他编辑器"}} {
		if dir := filepath.Join(geminiDir(), app[0], "conversations"); isDir(dir) {
			h := &home{id: app[0], name: app[1], dirs: []string{dir}, asker: ask(agycli.Bundled, cli, t3)}
			h.flags = []string{"--app_data_dir=" + app[0]}
			if app[0] == "antigravity" { // where no keyring can be used
				own := filepath.Join(geminiDir(), "jetski-standalone-oauth-token")
				h.apart = []string{own, own + "-unified"}
			}
			out = append(out, h)
		}
	}

	const data = "antigravity-acp"
	instances := 0
	for _, state := range []string{"userdata", "dev"} {
		parent := filepath.Join(base, state, "providers", "antigravity")
		es, _ := os.ReadDir(parent)
		for _, e := range es {
			dir := filepath.Join(parent, e.Name())
			if !isDir(filepath.Join(dir, data)) {
				continue
			}
			h := &home{id: "t3/" + state + "/" + e.Name(), name: "T3 Code", dirs: []string{filepath.Join(dir, data, "conversations")}}
			if instances++; instances > 1 {
				h.name += " " + strconv.Itoa(instances)
			}
			// The variables are those T3 Code sets. In what looks like an SSH session, agy keeps
			// the sign-in in a file of this directory. Otherwise it would look into the system's
			// keyring first and find the account of the terminal.
			h.asker = ask(t3, cli, agycli.Bundled)
			h.flags = []string{"--gemini_dir=" + dir, "--app_data_dir=" + data}
			h.env = []string{"AGY_ACP_FORCE_FILE_STORAGE=1", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0"}
			out = append(out, h)
		}
	}
	return out
}

var releaseID = regexp.MustCompile(`^[a-f0-9]{64}$`)

// t3Agy returns the agy that T3 Code installed for itself, or "".
func t3Agy(base string) string {
	system, arch, name := runtime.GOOS, runtime.GOARCH, "antigravity"
	if system == "windows" {
		system, name = "win32", "agy.exe"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	root := filepath.Join(base, "tools", "antigravity-acp", system+"-"+arch)
	var active struct {
		ID string `json:"releaseId"`
	}
	b, err := os.ReadFile(filepath.Join(root, "active.json"))
	if err != nil || json.Unmarshal(b, &active) != nil || !releaseID.MatchString(active.ID) {
		return ""
	}
	p := filepath.Join(root, "versions", active.ID, name)
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return p
}

// usesAPIKey reports whether the CLI is set up with a personal Gemini API key.
func usesAPIKey() bool {
	var v struct {
		Provider string `json:"modelProvider"`
	}
	b, _ := os.ReadFile(filepath.Join(geminiDir(), "antigravity-cli", "settings.json"))
	return json.Unmarshal(b, &v) == nil && v.Provider == "gemini"
}

// refreshHomes looks for data directories that appeared or are gone.
func (d *Daemon) refreshHomes(now time.Time) {
	known := map[string]*home{}
	for _, h := range d.homes {
		known[h.id] = h
	}
	d.homes = findHomes(d.cfg, file("agy.log"))
	here := map[string]bool{}
	for i, h := range d.homes {
		here[h.id], h.silent = true, &d.silent
		if old := known[h.id]; old != nil {
			d.homes[i] = old
		} else {
			h.vacant = d.lastHomes // zero when the client has just started
		}
	}
	d.lastHomes = now
	ids, err := d.q.homes()
	if err != nil {
		d.log.Print(err)
	}
	for _, id := range ids { // nobody is signed in where there is no directory
		if !here[id] {
			d.setLogin(id, login{ts: now.Unix()})
		}
	}
}

// uses reports whether there are conversations in a home.
func (d *Daemon) uses(h *home) bool {
	for _, w := range d.files {
		if w.home == h {
			return true
		}
	}
	return false
}

func (d *Daemon) checkAccount(ctx context.Context, now time.Time, h *home) {
	h.asked = now
	h.apiKey = h.id == "" && usesAPIKey()
	quick, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if d.agyVersion == "" {
		if paths := h.programs(); len(paths) > 0 {
			d.agyVersion = h.with(paths[0]).Version(quick)
		}
	}
	email, err := h.account(quick)
	d.changed = true
	h.stale = h.needsNewer(err)
	if h.stale && h.inUse(now) {
		d.spare.get(ctx, now, d.cfg, d.log)
	}
	if errors.As(err, new(agycli.TooOld)) {
		if l, _ := d.q.lastLogin(h.id); l.key != "" {
			return // the status line has told
		}
	}
	if err != nil && !errors.Is(err, agycli.ErrSignedOut) {
		if err.Error() != h.note {
			d.log.Printf("%s：%v", h.name, err)
		}
		h.note = err.Error()
		return
	}
	h.note, h.out = "", ""
	if out := (agycli.SignedOut{}); errors.As(err, &out) {
		h.out = out.Reason
	}
	d.signedIn(now, h, email, "")
}

// needsNewer reports whether only another agy could answer.
func (h *home) needsNewer(err error) bool {
	return errors.As(err, new(agycli.TooOld)) || errors.Is(err, errNoAgy) && h.id != ""
}

// inUse reports whether there was a conversation in the last two weeks.
func (h *home) inUse(now time.Time) bool {
	for _, dir := range h.dirs {
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			if i, err := e.Info(); err == nil && now.Sub(i.ModTime()) < 14*24*time.Hour {
				return true
			}
		}
	}
	return false
}

func (d *Daemon) signedIn(at time.Time, h *home, email, plan string) (key string) {
	l := login{ts: at.Unix(), plan: plan}
	if email != "" {
		l.key, l.email = d.cfg.AccountKey(email), MaskEmail(email)
	}
	if last, err := d.q.lastLogin(h.id); err == nil && last.key != l.key {
		h.pollNext, h.failed = time.Time{}, 0 // the quota of the new account is unknown
		if last.key == "" && !h.vacant.IsZero() {
			l.ts = min(l.ts, h.vacant.Unix()) // whatever was used since then is on the new account
		}
	}
	if email == "" {
		h.vacant = at
	}
	d.setLogin(h.id, l)
	return l.key
}

func (d *Daemon) setLogin(home string, l login) {
	d.changed = true
	if err := d.q.setLogin(home, l); err != nil {
		d.log.Print(err)
	}
}

// AccountState is what is known about one home, for `agy-meter status`.
type AccountState struct {
	Name   string `json:"name"`
	Email  string `json:"email,omitempty"` // masked
	Note   string `json:"note,omitempty"`
	Out    string `json:"out,omitempty"`
	APIKey bool   `json:"api_key,omitempty"`
}

// accounts lists the homes that are in use or have somebody signed in.
func (d *Daemon) accounts() (out []AccountState) {
	for _, h := range d.homes {
		if l, _ := d.q.lastLogin(h.id); l.email != "" || d.uses(h) {
			out = append(out, AccountState{h.name, l.email, d.noteOf(h), h.out, h.apiKey})
		}
	}
	return
}
