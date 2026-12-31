//go:build offline

package client

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/agydb"
	"agy-meter/internal/api"
	"agy-meter/internal/offline"
)

// The offline program writes what was used in some time into a file, and does nothing else. All of
// this belongs only to that program. The ordinary client is built without it and stays the same file,
// so that no device is asked to update because something changes here.

// Export is one run of it.
type Export struct {
	From, To time.Time // or none, for the last quota window of 7 days that is over
	Out      string    // a file that does not exist yet, or a directory; otherwise the current one
	Device   string    // otherwise the name of the host
	Yes      bool      // do not ask
	In       io.Reader // answers
	Say      io.Writer

	now     time.Time
	answers *bufio.Scanner
	problem []string // for the administrator
}

// owner is somebody who is signed in now, with everything that was used where they are. Only a client
// that runs all the time could tell who was signed in before.
type owner struct {
	email string // in full; only the masked one is ever written
	key   bool   // no account, but a personal API key
	place string
	note  string // why nobody can tell who it is, or how much quota is left
	calls []api.Call
	quota []api.Reading
}

func (o *owner) known() bool { return o.email != "" || o.key }

func (o *owner) name() string {
	switch {
	case o.key:
		return "Gemini API key"
	case o.email != "" && o.note != "":
		return MaskEmail(o.email) + "（查不到额度：" + o.note + "）"
	case o.email != "":
		return MaskEmail(o.email)
	}
	return "未知账号（" + strings.TrimSpace(o.place) + "：" + o.note + "）"
}

// span is a time in Unix seconds, without its end.
type span struct{ from, to int64 }

func (s span) String() string {
	const layout = "2006-01-02 15:04"
	return time.Unix(s.from, 0).Format(layout) + " – " + time.Unix(s.to, 0).Format(layout)
}

// period is what the user is asked to confirm.
type period struct {
	title string
	all   span
	// weeks has the quota windows that count instead, by account and family of models, if there are
	// any. Where one is not known, it is all of the time.
	weeks map[*owner]map[string]span
}

func (p *period) of(o *owner, family string) span {
	if s, ok := p.weeks[o][family]; ok {
		return s
	}
	return p.all
}

func (p *period) has(o *owner, c api.Call) bool {
	s := p.of(o, familyOf(c))
	return s.from <= c.TS && c.TS < s.to
}

var families = [][2]string{{"gemini", "Gemini"}, {"3p", "Claude/GPT"}}

// familyOf tells which quota a call was taken from, as in the bucket ids of agy.
func familyOf(c api.Call) string {
	if text := strings.ToLower(c.Model + " " + c.Label); strings.Contains(text, "gemini") || strings.Contains(text, "orchestrator") {
		return "gemini"
	}
	return "3p"
}

// Run shows what it is going to write, and asks first.
func (e *Export) Run(ctx context.Context) error {
	if e.now.IsZero() {
		e.now = time.Now()
	}
	e.answers = bufio.NewScanner(e.In)
	fmt.Fprintln(e.Say, "正在读取会话，查询账号和额度……")
	owners, err := e.gather(ctx)
	if ctx.Err() != nil {
		return errCancelled
	}
	if err != nil {
		return err
	}
	if len(owners) == 0 {
		return errors.New("没有找到用量记录")
	}
	p := e.lastWeek(owners)
	if !e.From.IsZero() {
		p = e.fixed(e.From, e.To)
	}
	for !e.Yes {
		text := "按回车导出；要换一段时间，请输入起止日期（例如 2026-12-01 2026-12-07）；输入 n 取消："
		some := e.list(owners, p)
		if !some {
			text = "没有可以导出的。请输入别的起止日期（例如 2026-12-01 2026-12-07），或者按回车退出："
		}
		answer, there := e.ask(ctx, text)
		if !there || !some && answer == "" || strings.EqualFold(answer, "n") {
			fmt.Fprintln(e.Say, "没有导出。")
			return nil
		}
		if answer == "" || strings.EqualFold(answer, "y") {
			break
		}
		from, to, err := Dates(answer, e.now)
		if err != nil {
			fmt.Fprintln(e.Say, err)
			continue
		}
		p = e.fixed(from, to)
	}
	if e.Yes && !e.list(owners, p) {
		return errors.New("没有可以导出的用量")
	}
	f := e.collect(ctx, owners, p)
	if ctx.Err() != nil {
		return errCancelled
	}
	return e.write(f)
}

var errCancelled = errors.New("已取消，没有导出")

// ask returns false if nobody is there to answer, or wants to go on.
func (e *Export) ask(ctx context.Context, text string) (answer string, there bool) {
	fmt.Fprint(e.Say, "\n", text)
	read := make(chan bool, 1)
	go func() { read <- e.answers.Scan() }()
	select {
	case there = <-read:
	case <-ctx.Done():
	}
	if !there {
		fmt.Fprintln(e.Say)
		return "", false
	}
	return strings.TrimSpace(e.answers.Text()), true
}

// gather reads all conversations. Wherever there are some, agy is asked who is signed in and how much
// quota is left.
func (e *Export) gather(ctx context.Context) (out []*owner, err error) {
	cfg, err := LoadConfig() // the ordinary client may be here as well
	if errors.Is(err, ErrNotEnrolled) {
		cfg, err = new(Config), nil
	}
	if err != nil {
		return nil, err
	}
	cfg.T3Home = cmp.Or(os.Getenv("T3CODE_HOME"), cfg.T3Home)
	log := filepath.Join(os.TempDir(), fmt.Sprintf("agy-meter-offline-%d.log", os.Getpid()))
	defer os.Remove(log)
	seen, broken, why := map[string]bool{}, 0, error(nil)
	for _, h := range findHomes(cfg, log) {
		o := &owner{place: h.name}
		if h.name[0] < 0x80 { // Latin letters stand apart
			o.place = " " + h.name + " "
		}
		for _, dir := range h.dirs {
			files, _ := filepath.Glob(filepath.Join(dir, "*.db"))
			for _, f := range files {
				calls, _, err := agydb.NewReader().Read(f)
				if err != nil && !errors.Is(err, agydb.ErrForeign) {
					broken, why = broken+1, err
				}
				for _, c := range calls {
					if !seen[c.ID] { // some conversations are copies of others
						seen[c.ID] = true
						o.calls = append(o.calls, api.Call{ID: c.ID, TS: c.Time.Unix(), Model: c.Model, Label: c.Label, Input: c.Input, CacheRead: c.CacheRead,
							CacheWrite: c.CacheWrite, Output: c.Output, Thinking: c.Thinking, App: h.appOf(c.Origin)})
					}
				}
			}
		}
		if len(o.calls) == 0 {
			continue
		}
		o.identify(ctx, h)
		if i := slices.IndexFunc(out, func(x *owner) bool { return o.known() && x.key == o.key && strings.EqualFold(x.email, o.email) }); i >= 0 {
			out[i].calls = append(out[i].calls, o.calls...)
			if len(out[i].quota) == 0 {
				out[i].quota = o.quota
			}
			continue
		}
		out = append(out, o)
	}
	if broken > 0 {
		e.problem = append(e.problem, fmt.Sprintf("%d 个会话读不出来，没有包含在内：%s", broken, anonymous(why.Error())))
		fmt.Fprintln(e.Say, e.problem[0])
	}
	return out, nil
}

func (o *owner) identify(ctx context.Context, h *home) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	email, err := h.account(ctx, true)
	switch {
	case errors.Is(err, agycli.ErrAPIKey):
		o.key = true
	case err != nil:
		o.note = anonymous(err.Error())
	case !enoughMemory():
		o.email, o.note = email, fmt.Sprintf("可用内存不到 %d MB", quotaMemoryMB)
	default:
		o.email = email
		if o.quota, err = h.usage(ctx); err != nil {
			o.note = anonymous(err.Error())
		}
	}
}

const week = 7 * 86400

// lastWeek is the quota window of 7 days before the running one. Every account has its own, and one for
// each family of models. If none is known, it is the last 7 days.
func (e *Export) lastWeek(owners []*owner) *period {
	p := &period{title: "上一个 7d 额度周期", weeks: map[*owner]map[string]span{}}
	for _, o := range owners {
		p.weeks[o] = map[string]span{}
		for _, f := range families {
			var times []int64
			for _, c := range o.calls {
				if familyOf(c) == f[0] {
					times = append(times, c.TS)
				}
			}
			i := slices.IndexFunc(o.quota, func(r api.Reading) bool { return r.Window == "weekly" && strings.HasPrefix(r.Bucket, f[0]+"-") })
			if i < 0 || len(times) == 0 {
				continue
			}
			slices.Sort(times)
			s := weekBefore(times, o.quota[i].ResetAt, e.now.Unix())
			if p.weeks[o][f[0]] = s; p.all.to == 0 {
				p.all = s
			}
			p.all = span{min(p.all.from, s.from), max(p.all.to, s.to)}
		}
	}
	if p.all.to == 0 {
		return &period{title: "没有查到额度周期，改为最近 7 天", all: span{e.now.Unix() - week, e.now.Unix()}}
	}
	return p
}

// weekBefore works out the window before the one that ends then, or before now if none is running. A
// window begins with the first use after the end of the one before. The server does the same.
func weekBefore(times []int64, ends, now int64) span {
	to := now
	if ends > now {
		to = ends - week
	}
	n, _ := slices.BinarySearch(times, to-120) // clocks are never quite the same
	if n == 0 {
		return span{to - week, to}
	}
	i, _ := slices.BinarySearch(times, times[n-1]-week+1) // it cannot have begun before that
	from := min(times[i], to-week)
	return span{from, min(from+week, to)}
}

func (e *Export) fixed(from, to time.Time) *period {
	return &period{title: "指定的时间", all: span{from.Unix(), min(to.Unix(), e.now.Unix()+1)}}
}

// list reports whether there is any usage.
func (e *Export) list(owners []*owner, p *period) (some bool) {
	fmt.Fprint(e.Say, "\n", p.title)
	if p.weeks == nil {
		fmt.Fprint(e.Say, "  ", p.all)
	}
	fmt.Fprintln(e.Say)
	for _, o := range owners {
		var lines []string
		for _, f := range families {
			calls, tokens := 0, int64(0)
			for _, c := range o.calls {
				if familyOf(c) == f[0] && p.has(o, c) {
					calls, tokens = calls+1, tokens+c.Input+c.CacheRead+c.CacheWrite+c.Output
				}
			}
			s, own := p.weeks[o][f[0]]
			if calls == 0 && !own {
				continue
			}
			line := fmt.Sprintf("    %-10s  ", f[1])
			if p.weeks != nil {
				if !own {
					s = p.all
				}
				line += s.String() + "  "
			}
			some = some || calls > 0
			lines = append(lines, line+fmt.Sprintf("%5d 次调用  %7s token", calls, short(tokens)))
		}
		if len(lines) > 0 {
			fmt.Fprintf(e.Say, "  %s\n%s\n", o.name(), strings.Join(lines, "\n"))
		}
	}
	return some
}

func short(n int64) string {
	switch x := float64(n); {
	case n >= 1e9:
		return fmt.Sprintf("%.2fB", x/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", x/1e6)
	case n >= 1e4:
		return fmt.Sprintf("%.1fK", x/1e3)
	}
	return strconv.FormatInt(n, 10)
}

// collect puts together what was agreed on. Where agy could not tell who is signed in, the user can.
func (e *Export) collect(ctx context.Context, owners []*owner, p *period) *offline.File {
	f := &offline.File{Head: offline.Head{MadeAt: e.now.Unix(), From: p.all.from, To: p.all.to, Device: e.Device,
		Client: api.Client{Version: api.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}}}
	if f.Device == "" {
		f.Device, _ = os.Hostname()
	}
	keys := map[string]string{} // by address
	for _, o := range owners {
		var calls []api.Call
		for _, c := range o.calls {
			if p.has(o, c) {
				calls = append(calls, c)
			}
		}
		if len(calls) == 0 {
			continue
		}
		for !o.known() && !e.Yes {
			answer, _ := e.ask(ctx, fmt.Sprintf("不知道%s里登录的是哪个账号（%s）。请输入它的邮箱，文件里只会有脱敏以后的；不清楚就直接按回车：", o.place, o.note))
			if answer == "" {
				break
			}
			if MaskEmail(answer) != "***" {
				o.email = answer
			}
		}
		acct := api.AcctAPIKey
		switch {
		case o.email != "":
			address := strings.ToLower(o.email)
			if keys[address] == "" {
				keys[address] = strconv.Itoa(len(keys) + 1)
				f.Accounts = append(f.Accounts, api.Account{Key: keys[address], Email: MaskEmail(o.email), Current: true})
			}
			acct = keys[address]
		case !o.key:
			acct = ""
			e.problem = append(e.problem, "不知道"+o.place+"里登录的账号："+o.note)
		}
		for i := range calls {
			calls[i].Acct = acct
		}
		for _, r := range o.quota {
			r.Acct, r.At = acct, e.now.Unix()
			f.Quota = append(f.Quota, r)
		}
		f.Usage = append(f.Usage, calls...)
	}
	slices.SortStableFunc(f.Usage, func(a, b api.Call) int { return cmp.Compare(a.TS, b.TS) })
	f.Problem = strings.Join(e.problem, "\n")
	return f
}

var notInNames = regexp.MustCompile(`[\\/:*?"<>|\s\x00-\x1f]+`)

func (e *Export) write(f *offline.File) error {
	if len(f.Usage) > offline.MaxCalls {
		return fmt.Errorf("有 %d 次调用，一个文件最多 %d 次，请分几段导出", len(f.Usage), offline.MaxCalls)
	}
	path := e.Out
	if path == "" || isDir(path) {
		day := func(t int64) string { return time.Unix(t, 0).Format("20060102") }
		base := filepath.Join(path, fmt.Sprintf("agy-meter-%s-%s-%s", notInNames.ReplaceAllString(f.Device, "-"), day(f.From), day(f.To-1)))
		path = base + ".jsonl"
		for i := 2; exists(path); i++ {
			path = fmt.Sprintf("%s-%d.jsonl", base, i)
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if exists(path) {
		return fmt.Errorf("%s 已存在", path)
	}
	var b bytes.Buffer
	if err := f.Write(&b); err != nil {
		return err
	}
	if err := WriteFile(path, b.Bytes(), 0o600); err != nil {
		return fmt.Errorf("没能写入文件：%w。可以用 --out 换一个位置", err)
	}
	fmt.Fprintf(e.Say, "\n已导出 %d 次调用：%s\n请把这个文件交给管理员，在面板的“设备与账号”页导入。\n", len(f.Usage), path)
	return nil
}

var dated = regexp.MustCompile(`(\d{4})[-/.](\d{1,2})[-/.](\d{1,2})(?:[ T](\d{1,2}):(\d{2}))?`)

// Dates reads two dates, of which the second one is included. Both can have a time as well. Without
// the second one, it is until now.
func Dates(text string, now time.Time) (from, to time.Time, err error) {
	unclear := errors.New("请按 2026-12-01 2026-12-07 这样的格式输入起止日期")
	found := dated.FindAllStringSubmatch(text, -1)
	if len(found) == 0 || len(found) > 2 || strings.TrimSpace(dated.ReplaceAllString(text, "")) != "" {
		return from, to, unclear
	}
	times := []time.Time{{}, now}
	for i, m := range found {
		var n [5]int
		for k := range n {
			n[k], _ = strconv.Atoi(m[k+1])
		}
		t := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], 0, 0, time.Local)
		if n[1] > 12 || n[3] > 24 || n[4] > 59 || time.Date(n[0], time.Month(n[1]), n[2], 12, 0, 0, 0, time.Local).Day() != n[2] {
			return from, to, unclear
		}
		if i == 1 && m[4] == "" {
			t = t.AddDate(0, 0, 1)
		}
		times[i] = t
	}
	if !times[0].Before(times[1]) {
		return from, to, errors.New("开始时间要早于结束时间")
	}
	return times[0], times[1], nil
}
