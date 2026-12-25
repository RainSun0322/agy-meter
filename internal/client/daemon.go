package client

import (
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"agy-meter/internal/agydb"
	"agy-meter/internal/api"
)

const (
	tick          = 2 * time.Second
	fullScanEvery = time.Minute      // look for new files
	hotFor        = 10 * time.Minute // keep checking a file this long after a change
	redecodeEvery = 5 * time.Minute  // decode all rows of an active file again
	heartbeat     = 5 * time.Minute
	accountEvery  = 2 * time.Minute  // at most, when sessions start
	quiet         = time.Minute      // after this long, somebody else may be signed in
	quotaEvery    = 15 * time.Minute // at most, while usage is reported at once
	quotaRetry    = 30 * time.Minute // after a question without an answer; then ever longer
	quotaMemoryMB = 600              // agy usage was seen to need almost 300 MB
)

// lateTimes is set where the time of a file may not change until its writer closes it.
var lateTimes = runtime.GOOS == "windows"

type watched struct {
	home     *home
	stamp    string
	changed  time.Time
	next     time.Time
	redecode time.Time
	forced   time.Time
}

type Daemon struct {
	cfg *Config
	q   *Queue
	rd  *agydb.Reader
	log *log.Logger
	up  uploader

	homes     []*home // the user's own first
	lastHomes time.Time
	changed   bool // what `status` shows has to be written again
	files     map[string]*watched
	dirs      map[string]time.Time
	lastFull  time.Time
	problems  map[string]string // by file, reported until the file reads well again

	statusMod  time.Time
	kickMod    time.Time
	agyVersion string
	wrong      string // what the server was last told to be wrong

	spare *spare

	pace   api.Pace    // what the server wishes, as far as known
	told   bool        // by the server, since the start
	silent atomic.Bool // agy must not be asked for the quota

	readings map[string]api.Reading // last one queued, by account and bucket
	quotaAt  map[string]int64       // when the quota of an account was last read, here or elsewhere
	usedAt   map[string]int64       // when an account was last seen in use on this device
	polling  bool
	pollDone chan pollResult

	syncing  bool
	syncDone chan syncResult
}

type pollResult struct {
	home    *home
	at      time.Time
	version string // of agy, if that was not known
	email   string
	err     error // about the account
	quota   bool  // was asked for, too
	rs      []api.Reading
	failure error // to get that
}

func newDaemon(cfg *Config, q *Queue, out io.Writer) (*Daemon, error) {
	d := &Daemon{cfg: cfg, q: q, rd: agydb.NewReader(), log: log.New(out, "", log.LstdFlags), files: map[string]*watched{},
		dirs: map[string]time.Time{}, problems: map[string]string{}, readings: map[string]api.Reading{}, quotaAt: map[string]int64{},
		pollDone: make(chan pollResult, 1), syncDone: make(chan syncResult, 1), up: uploader{cfg: cfg}, spare: newSpare()}
	d.follow(ReadState().Pace)
	var err error
	if d.usedAt, err = q.lastUsed(); err != nil {
		return nil, err
	}
	stamps, err := q.stamps()
	if err != nil {
		return nil, err
	}
	for p, s := range stamps {
		d.files[p] = &watched{stamp: s}
	}
	d.refreshHomes(time.Now())
	return d, nil
}

// Run is the background process. With wait it queues up behind another instance
// instead of exiting, which is what a service manager needs.
func Run(ctx context.Context, wait bool) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	release, ok, err := lock(wait)
	if err != nil || !ok {
		return err
	}
	defer release()
	q, err := OpenQueue()
	if err != nil {
		return err
	}
	defer q.Close()
	out := io.Writer(os.Stderr)
	if f, err := openLog(); err == nil {
		defer f.Close()
		out = f
	}
	d, err := newDaemon(cfg, q, out)
	if err != nil {
		return err
	}
	d.log.Printf("agy-meter %s 启动，上报到 %s", api.Version, cfg.Server)
	writePID()
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		d.step(ctx, time.Now())
		select {
		case <-ctx.Done():
			d.log.Print("退出")
			return nil
		case <-t.C:
		}
		if _, err := os.Stat(StopFile()); err == nil {
			d.log.Print("收到停止请求，退出")
			return nil
		}
	}
}

func openLog() (*os.File, error) {
	p := file("client.log")
	if st, err := os.Stat(p); err == nil && st.Size() > 1<<20 {
		os.Rename(p, p+".old")
	}
	return os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// step does one round of work. Account changes are handled before scanning, so that
// calls made right after a sign-in are attributed correctly.
func (d *Daemon) step(ctx context.Context, now time.Time) {
	session, kicked := d.takeKick()
	d.takeStatus(now)
	d.takeSpare(now)
	for i, h := range d.homes {
		if h.asked.IsZero() || (i == 0 && session && now.Sub(h.asked) > accountEvery) {
			d.checkAccount(ctx, now, h)
		}
	}
	d.scan(ctx, now, kicked)
	select {
	case r := <-d.pollDone:
		d.takePoll(ctx, now, r)
	default:
	}
	d.maybePoll(ctx, now)
	if d.changed {
		d.changed = false
		s := ReadState()
		s.Accounts, s.Problem = d.accounts(), d.problem()
		s.save()
		if s.Problem != d.wrong {
			d.wrong = s.Problem
			d.up.soon(now)
		}
	}
	d.sync(ctx, now)
}

func (d *Daemon) takeKick() (session, kicked bool) {
	st, err := os.Stat(file("kick"))
	if err != nil || st.ModTime().Equal(d.kickMod) {
		return false, false
	}
	first := d.kickMod.IsZero()
	d.kickMod = st.ModTime()
	b, _ := os.ReadFile(file("kick"))
	return strings.HasPrefix(string(b), "SessionStart"), !first
}

// scan reads databases that changed. Each round only looks at the directories and at
// recently active files; everything is listed once a minute.
func (d *Daemon) scan(ctx context.Context, now time.Time, force bool) {
	full := force || now.Sub(d.lastFull) >= fullScanEvery
	if full {
		d.refreshHomes(now)
	}
	for _, h := range d.homes {
		for _, dir := range h.dirs {
			if st, err := os.Stat(dir); err == nil && !st.ModTime().Equal(d.dirs[dir]) {
				d.dirs[dir], full = st.ModTime(), true // agy creates or removes a -wal file here
			}
		}
	}
	if full {
		d.lastFull = now
		seen := map[string]bool{}
		for _, h := range d.homes {
			for _, dir := range h.dirs {
				es, _ := os.ReadDir(dir)
				for _, e := range es {
					if p := filepath.Join(dir, e.Name()); strings.HasSuffix(p, ".db") && !e.IsDir() {
						seen[p] = true
						if d.files[p] == nil {
							d.files[p] = &watched{}
						}
						d.files[p].home = h
					}
				}
			}
		}
		for p := range d.files {
			if !seen[p] {
				delete(d.files, p)
				delete(d.problems, p)
				d.rd.Forget(p)
			}
		}
	}
	for p, w := range d.files {
		if (full || now.Sub(w.changed) < hotFor) && now.After(w.next) {
			d.readFile(ctx, now, p, w, force)
		}
	}
}

func (d *Daemon) readFile(ctx context.Context, now time.Time, path string, w *watched, force bool) {
	s, err := agydb.StampOf(path)
	if err != nil {
		return
	}
	same := stampText(s) == w.stamp
	if same {
		// Conversations that are open are read now and then even if they look the same.
		open := s.WalSize > 0 && (force || lateTimes && now.Sub(w.forced) > 20*time.Second)
		if !open {
			return
		}
		w.forced = now
	}
	w.changed = now
	if now.Sub(w.redecode) > redecodeEvery {
		d.rd.Forget(path) // catches a rewound row replaced by one of the same size
		w.redecode = now
	}
	start := time.Now()
	calls, note, err := d.rd.Read(path)
	w.next = now.Add(20 * time.Since(start)) // large files never take more than 5% of a core
	switch {
	case errors.Is(err, agydb.ErrForeign):
		w.stamp = stampText(s)
		return
	case errors.Is(err, agydb.ErrFormat):
		w.stamp = stampText(s)
		d.problems[path] = "会话库格式无法识别，已停止统计该文件：" + err.Error()
		d.log.Print(d.problems[path])
		return
	case err != nil:
		return // busy or being written; the next round tries again
	}
	delete(d.problems, path)
	if note != "" {
		d.problems[path] = note
	}
	if h := w.home; !same || d.q.unseen(d.cfg, calls) { // being open is not being used
		if h.again.IsZero() && now.Sub(h.changed) > quiet && now.Sub(h.asked) > quiet {
			d.checkAccount(ctx, now, h) // somebody else may have signed in
		}
		h.changed = now
	}
	acct, err := d.q.loginAt(w.home.id)
	if err == nil {
		if w.home.apiKey && (w.home.id != "" || strings.Contains(filepath.ToSlash(path), "/antigravity-cli/")) {
			acct = func(int64) string { return api.AcctAPIKey }
		}
		var used map[string]bool
		used, err = d.q.addCalls(d.cfg, path, stampText(s), calls, acct, w.home.appOf)
		for who := range used {
			d.usedAt[who] = now.Unix()
			w.home.failed = 0 // there is a new reason to ask
			if soon := now.Add(quotaRetry); w.home.pollNext.After(soon) {
				w.home.pollNext = soon
			}
			d.up.wake()
		}
		if h := w.home; used[waiting+h.id] && h.note == "" && h.again.IsZero() {
			h.again = h.asked.Add(h.wait(now)) // somebody must have signed in after all
		}
	}
	if err != nil {
		d.rd.Forget(path)
		d.log.Print(err)
		return
	}
	w.stamp = stampText(s)
}

// maybePoll asks agy in the background, one home at a time: who is signed in, where the last
// answer did not help, and for the quota, where the last reading is old. Before the server has
// answered it is not known whether that is wanted, or what others have read.
func (d *Daemon) maybePoll(ctx context.Context, now time.Time) {
	for _, h := range d.homes {
		if d.polling {
			return
		}
		if now.Before(h.again) {
			continue
		}
		quota := d.told && !d.pace.NoPoll && d.wantsQuota(now, h)
		if quota || !h.again.IsZero() && d.uses(h) {
			d.poll(ctx, now, h, quota)
		}
	}
}

func (d *Daemon) wantsQuota(now time.Time, h *home) bool {
	cur, err := d.q.lastLogin(h.id)
	if err != nil || cur.key == "" || h.pollNext.After(now) || !d.quotaIsOld(now, h, cur.key) {
		return false
	}
	h.pollNext = now.Add(5 * time.Minute)
	return enoughMemory()
}

func enoughMemory() bool {
	mb := freeMemoryMB()
	return mb < 0 || mb >= quotaMemoryMB
}

// quotaIsOld reports whether the last reading of an account says too little: it was used
// since then, or the server wants to know every now and then. An account that nobody has
// read yet is worth one question in any case.
func (d *Daemon) quotaIsOld(now time.Time, h *home, acct string) bool {
	last, every := d.quotaAt[acct], d.up.every // another device or home may have asked as well
	if every == 0 {
		every = quotaEvery
	}
	age, idle := now.Sub(time.Unix(last, 0)), time.Duration(d.pace.Idle)*time.Second
	return last == 0 && h.failed == 0 || d.usedAt[acct] > last && age >= every || idle > 0 && age >= max(idle, d.up.every)
}

func (d *Daemon) poll(ctx context.Context, now time.Time, h *home, quota bool) {
	d.polling = true
	r, unknown := pollResult{home: h, at: now, quota: quota}, d.agyVersion == ""
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if unknown {
			r.version = h.version(ctx)
		}
		if r.email, r.err = h.account(ctx, true); r.err == nil && quota {
			r.rs, r.failure = h.usage(ctx)
		}
		for i := range r.rs {
			r.rs[i].At = now.Unix() // what is used from here on may be missing
		}
		d.pollDone <- r
	}()
}

func (d *Daemon) takePoll(ctx context.Context, now time.Time, r pollResult) {
	h, key := r.home, ""
	d.polling = false
	if d.agyVersion == "" {
		d.agyVersion = r.version
	}
	switch {
	case !h.asked.After(r.at):
		key = d.learn(ctx, now, r.at, h, r.email, r.err)
	case r.err == nil: // in the meantime the status line has told, for example
		key = d.cfg.AccountKey(r.email)
	}
	switch {
	case !r.quota || !h.again.IsZero(): // the account comes first
	case r.err != nil || r.failure != nil:
		h.pollNext = now.Add(min(quotaRetry<<h.failed, 24*time.Hour))
		h.failed = min(h.failed+1, 6)
		if r.failure != nil {
			d.log.Printf("%s：%v", h.name, r.failure)
		}
	default:
		h.failed = 0
		d.addReadings(key, r.rs)
	}
}

// addReadings queues gauges that moved, and unchanged ones every few minutes so the
// server knows how fresh they are.
func (d *Daemon) addReadings(key string, rs []api.Reading) {
	if key == "" {
		return
	}
	var out []api.Reading
	for _, r := range rs {
		r.Acct = key
		d.quotaAt[key] = max(d.quotaAt[key], r.At)
		last, ok := d.readings[key+"|"+r.Bucket]
		moved := r.Remaining != last.Remaining || max(r.ResetAt-last.ResetAt, last.ResetAt-r.ResetAt) > 90
		if ok && !moved && r.At-last.At < int64(heartbeat/time.Second) {
			continue
		}
		d.readings[key+"|"+r.Bucket] = r
		out = append(out, r)
	}
	if len(out) == 0 {
		return
	}
	if err := d.q.addReadings(out); err != nil {
		d.log.Print(err)
	}
	d.up.wake()
}

// follow takes over what the server wishes.
func (d *Daemon) follow(p api.Pace) {
	if d.pace.NoPoll && !p.NoPoll {
		for _, h := range d.homes {
			if h.stale { // an old agy can now say at least whether anybody is signed in
				h.asked = time.Time{}
			}
		}
	}
	d.pace, d.up.every = p, time.Duration(p.Every)*time.Second
	d.silent.Store(p.NoPoll)
}

type syncResult struct {
	pace    api.Pace
	quotaAt map[string]int64
	pending int
	sent    bool // something new
	err     error
}

// sync sends in the background: a slow network must not delay scanning, because a
// rewound conversation loses its records.
func (d *Daemon) sync(ctx context.Context, now time.Time) {
	select {
	case r := <-d.syncDone:
		d.syncing = false
		for k, at := range r.quotaAt {
			d.quotaAt[k] = max(d.quotaAt[k], at)
		}
		if r.err != nil {
			d.log.Printf("上报失败：%v", r.err)
			d.up.failed(now)
		} else {
			d.up.ok(now, r.sent)
			d.follow(r.pace)
			if d.told = true; r.pending > 0 {
				d.up.wake()
			}
		}
		d.writeState(now, r.err, r.pending)
	default:
	}
	contact, all := d.up.due(now)
	if d.up.every > 0 && !d.told {
		all = false // the first report can take a reading along that nobody has asked for yet
	}
	if d.syncing || !contact || all && d.up.every > 0 && d.polling { // so can this one
		return
	}
	if d.syncing = true; all {
		d.up.woken = false
	}
	base := d.report()
	go func() { d.syncDone <- sendAll(ctx, d.q, d.up.cfg, base, all) }()
}

func (d *Daemon) report() api.Report {
	return api.Report{Schema: api.Schema, Problem: d.problem(),
		Client: api.Client{Version: api.Version, OS: runtime.GOOS, Arch: runtime.GOARCH, Agy: d.agyVersion}}
}

// sendAll sends every waiting record in batches, or, unless all is set, one report that only
// says how many there are.
func sendAll(ctx context.Context, q *Queue, cfg *Config, base api.Report, all bool) (r syncResult) {
	c := httpClient()
	for {
		rep, done := base, func() error { return nil }
		rep.SentAt = time.Now().Unix()
		if r.err = q.whoIsIn(&rep); r.err == nil && all {
			done, r.err = q.batch(&rep)
		}
		if r.err != nil {
			return
		}
		r.pending, _ = q.pending()
		rep.Pending = max(0, r.pending-len(rep.Usage)-len(rep.Quota))
		var reply api.Reply
		if r.err = post(ctx, c, cfg.Server+"/v1/ingest", cfg.Token, rep, &reply); r.err != nil {
			return
		}
		if r.err = done(); r.err != nil {
			return
		}
		r.quotaAt, r.pace, r.pending = reply.QuotaAt, reply.Pace, rep.Pending
		r.sent = r.sent || len(rep.Usage)+len(rep.Quota) > 0
		if !all || rep.Pending == 0 {
			return
		}
	}
}

// problem tells the server what needs attention, one thing per line. A question that went
// without an answer only once does not.
func (d *Daemon) problem() string {
	var out []string
	for _, h := range d.homes {
		if h.note == "" || !h.again.IsZero() && h.tries < 2 || !d.uses(h) || h.stale && d.spare.busy() {
			continue
		}
		l, _ := d.q.lastLogin(h.id)
		if l.key != "" && !h.again.IsZero() && d.lastFull.Sub(h.changed) > time.Hour {
			continue // matters only once it is used again
		}
		name := h.name
		if name[0] < 0x80 { // Latin letters stand apart
			name = " " + name + " "
		}
		if l.key != "" {
			out = append(out, "没能确认"+name+"里登录的账号，仍按原来的统计："+d.noteOf(h))
		} else {
			out = append(out, "无法识别"+name+"里登录的账号："+d.noteOf(h))
		}
	}
	for _, p := range d.problems {
		if n := len(d.problems); n > 1 {
			p += "（共 " + itoa(n) + " 个文件）"
		}
		out = append(out, p)
		break
	}
	return anonymous(strings.Join(out, "\n"))
}

// anonymous leaves out the user's directory, which often has their name.
func anonymous(s string) string {
	if dir, err := os.UserHomeDir(); err == nil && len(dir) > 3 {
		s = strings.ReplaceAll(strings.ReplaceAll(s, dir, "~"), filepath.ToSlash(dir), "~")
	}
	return s
}

func jitter(t time.Duration) time.Duration {
	return t + time.Duration(rand.Int64N(int64(t)/4+1))
}
