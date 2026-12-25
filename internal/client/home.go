package client

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	again    time.Time // when to ask once more, or zero
	tries    int       // answers in a row without an account
	changed  time.Time // when a conversation last changed
	pollNext time.Time // no question about the quota before
	failed   int       // questions about it in a row that got no answer
	apiKey   bool
	note     string // why the account is unknown, if agy could not tell
	out      string // why nobody is signed in, if agy said so
	stale    bool   // only a newer agy could tell
	found    string // the programs there were to ask
}

// asker puts questions about one data directory to whatever agy there is on this machine.
// The CLI does not have to be installed: the IDE and T3 Code bring their own, and where all
// of them are too old, the client gets one (see spare).
type asker struct {
	owner    func() []string // the program that writes the directory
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
	known  map[string]identity // the programs, as long as they stay the same
}

type identity struct {
	version string
	foreign bool // only has the name of agy
}

var (
	errNoAgy = errors.New("没有找到 agy 程序")
	errApart = errors.New("应用把登录存在单独的文件里，agy 查询不到")
)

func (a *asker) with(path string) agycli.CLI {
	return agycli.CLI{Path: path, Log: a.log, Flags: a.flags, Env: a.env}
}

// account returns the address of who is signed in. With patience it also does what takes
// longer, but may help.
func (a *asker) account(ctx context.Context, patient bool) (string, error) {
	err, first := errNoAgy, ""
	for _, p := range a.programs() {
		if a.identify(ctx, p).foreign {
			continue
		}
		email, e := a.with(p).Account(ctx)
		if patient && errors.Is(e, agycli.ErrNoAddress) && a.probe(quotaRetry) {
			a.with(p).Usage(ctx) // for this, agy renews a sign-in that has run out
			email, e = a.with(p).Account(ctx)
		}
		if errors.As(e, new(agycli.TooOld)) {
			err, first = e, cmp.Or(first, p)
			continue
		}
		a.mu.Lock()
		a.last = p
		a.mu.Unlock()
		if errors.Is(e, agycli.ErrSignedOut) && slices.ContainsFunc(a.apart, exists) {
			e = errApart
		}
		return email, e
	}
	if !slices.Contains(a.owner(), first) || a.silent != nil && a.silent.Load() {
		return "", err
	}
	// An old agy can tell at least whether anybody signed in with itself, when it is asked for
	// the quota. That takes longer.
	if a.probe(time.Hour) {
		_, e := a.with(first).Usage(ctx)
		a.mu.Lock()
		a.nobody = errors.Is(e, agycli.ErrSignedOut)
		a.mu.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nobody {
		return "", agycli.SignedOut{}
	}
	return "", err
}

// identify asks a program once what it is.
func (a *asker) identify(ctx context.Context, path string) identity {
	a.mu.Lock()
	id, ok := a.known[path]
	a.mu.Unlock()
	if ok {
		return id
	}
	id.version, id.foreign = a.with(path).Identify(ctx)
	if a.mu.Lock(); ctx.Err() == nil { // otherwise it had no time to answer
		if a.known == nil {
			a.known = map[string]identity{}
		}
		a.known[path] = id
	}
	a.mu.Unlock()
	return id
}

// probe reports whether agy may be asked for the quota only to learn more about a sign-in.
func (a *asker) probe(every time.Duration) bool {
	if a.silent != nil && a.silent.Load() || !enoughMemory() {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Since(a.probed) < every {
		return false
	}
	a.probed = time.Now()
	return true
}

// version returns that of the program which is asked first.
func (a *asker) version(ctx context.Context) string {
	for _, p := range a.programs() {
		if id := a.identify(ctx, p); !id.foreign {
			return id.version
		}
	}
	return ""
}

// forget drops what is known about the programs, because they are others now.
func (a *asker) forget() {
	a.mu.Lock()
	a.probed, a.nobody, a.known = time.Time{}, false, nil
	a.mu.Unlock()
}

// inventory describes the programs that can be asked. It changes when one is installed,
// updated or removed.
func (a *asker) inventory() string {
	var b strings.Builder
	for _, p := range a.programs() {
		if st, err := os.Stat(p); err == nil {
			fmt.Fprintln(&b, p, st.Size(), st.ModTime().UnixNano())
		}
	}
	return b.String()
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

// account returns the address of who is signed in to a home.
func (h *home) account(ctx context.Context, patient bool) (string, error) {
	if h.id == "" && usesAPIKey() {
		return "", agycli.ErrAPIKey
	}
	return h.asker.account(ctx, patient)
}

func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }
func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// findHomes lists the data directories that exist now; that of the CLI comes first and is
// always there.
func findHomes(cfg *Config, log string) []*home {
	agycli.RefreshEnv()
	base := cfg.T3Home
	if base == "" {
		h, _ := os.UserHomeDir()
		base = filepath.Join(h, ".t3")
	}
	one := func(f func() string) func() []string {
		return func() []string { return slices.DeleteFunc([]string{f()}, func(p string) bool { return p == "" }) }
	}
	cli, t3, bundled := func() []string { return agycli.All(cfg.Agy) }, one(func() string { return t3Agy(base) }), one(agycli.Bundled)
	ask := func(order ...func() []string) *asker {
		return &asker{log: log, owner: order[0], programs: func() (out []string) {
			for _, f := range append(order, one(spareAgy)) {
				for _, p := range f() {
					if !slices.Contains(out, p) {
						out = append(out, p)
					}
				}
			}
			return
		}}
	}

	out := []*home{{name: "终端", dirs: append([]string{filepath.Join(geminiDir(), "antigravity-cli", "conversations")}, cfg.Roots...),
		asker: ask(cli, bundled, t3)}}
	for _, app := range [][2]string{{"antigravity", "App、IDE"}, {"antigravity-ide", "IDE"}, {"antigravity-acp", "其他编辑器"}} {
		if dir := filepath.Join(geminiDir(), app[0], "conversations"); isDir(dir) {
			h := &home{id: app[0], name: app[1], dirs: []string{dir}, asker: ask(bundled, cli, t3)}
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
			h.asker = ask(t3, cli, bundled)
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
		found := h.inventory()
		if old := known[h.id]; old != nil {
			if d.homes[i] = old; old.found != found { // another program may know more
				old.again, old.tries, old.pollNext, old.failed = now, 0, time.Time{}, 0
				old.forget()
				d.agyVersion = ""
			}
		} else if !d.lastHomes.IsZero() { // it has appeared since then
			d.setLogin(h, login{ts: d.lastHomes.Unix()})
		}
		d.homes[i].found = found
	}
	d.lastHomes = now
	ids, err := d.q.homes()
	if err != nil {
		d.log.Print(err)
	}
	for _, id := range ids { // nobody is signed in where there is no directory
		if !here[id] {
			d.setLogin(&home{id: id, name: id}, login{ts: now.Unix()})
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
	quick, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if d.agyVersion == "" {
		d.agyVersion = h.version(quick)
	}
	email, err := h.account(quick, false)
	at := now
	if !h.changed.IsZero() && now.Sub(h.changed) > quiet {
		at = h.changed.Add(time.Second) // what was used since then is noticed only now
	}
	d.learn(ctx, now, at, h, email, err)
}

// learn takes note of what agy said at some time about who is signed in to a home. It returns
// the key of the account, if there is one.
func (d *Daemon) learn(ctx context.Context, now, at time.Time, h *home, email string, err error) string {
	last, _ := d.q.lastLogin(h.id)
	d.changed = true
	h.asked, h.again, h.out = now, time.Time{}, ""
	h.apiKey, h.stale = errors.Is(err, agycli.ErrAPIKey), h.needsNewer(err)
	if h.stale && h.inUse(now) {
		d.spare.get(ctx, now, d.cfg, d.log)
	}
	if err == nil {
		h.note, h.tries = "", 0
		return d.signedIn(at, h, email)
	}
	h.tries = min(h.tries+1, 7)
	out := agycli.SignedOut{}
	switch {
	case errors.As(err, &out):
		h.note, h.out = "", out.Reason
		if last.key != "" { // agy also says so when it could not read what is stored
			h.again = now.Add(h.wait(now))
		}
	case last.key != "" && errors.As(err, new(agycli.TooOld)):
		h.note = "" // the status line has told
		return ""
	default:
		if err.Error() != h.note {
			d.log.Printf("%s：%v", h.name, err)
		}
		h.note = err.Error()
		if !h.stale && !errors.Is(err, errNoAgy) && !errors.Is(err, errApart) { // it may pass
			h.again = now.Add(h.wait(now))
		}
		if last.key != "" {
			return "" // most likely that has not changed
		}
	}
	return d.signedIn(at, h, "")
}

// wait returns how long to leave before agy is asked again after an answer that did not help.
func (h *home) wait(now time.Time) time.Duration {
	longest := 5 * time.Minute
	if now.Sub(h.changed) > time.Hour {
		longest = 30 * time.Minute
	}
	return min(15*time.Second<<h.tries, longest)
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

// signedIn records who is signed in to a home, or without an address that this is not known.
func (d *Daemon) signedIn(at time.Time, h *home, email string) (key string) {
	l := login{ts: at.Unix()}
	if email != "" {
		l.key, l.email = d.cfg.AccountKey(email), MaskEmail(email)
	}
	d.setLogin(h, l)
	return l.key
}

func (d *Daemon) setLogin(h *home, l login) {
	d.changed = true
	last, err := d.q.setLogin(h.id, l)
	if err != nil {
		d.log.Print(err)
	}
	if err != nil || l.key == last.key {
		return
	}
	if l.key == "" {
		d.log.Printf("%s：%s 已退出登录", h.name, last.email)
		return
	}
	d.log.Printf("%s：登录的账号是 %s", h.name, l.email)
	h.pollNext, h.failed = time.Time{}, 0 // its quota may be unknown
	if at := d.usedAt[waiting+h.id]; at > 0 {
		d.usedAt[l.key] = max(d.usedAt[l.key], at)
		delete(d.usedAt, waiting+h.id)
	}
	d.up.wake()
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
