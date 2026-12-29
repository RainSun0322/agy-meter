package server

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxWebhooks  = 10
	giveUpAfter  = 20 // failures in a row before a webhook is switched off
	retryPending = 5  // attempts per message
)

type webhook struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	URL        string    `json:"url"`
	Thresholds []float64 `json:"thresholds"` // percent remaining
	OnReset    bool      `json:"on_reset"`
	OnLimit    bool      `json:"on_limit"` // when somebody exceeds a limit
	Buckets    []string  `json:"buckets"`  // empty for all
	Pools      []int64   `json:"pools"`    // empty for all visible ones
	Active     bool      `json:"active"`
	LastAt     int64     `json:"last_at"`
	LastError  string    `json:"last_error,omitempty"`

	user int64
}

// message is one notification, before it is shaped for a service.
type message struct {
	Event     string  `json:"event"` // quota_low, quota_reset, limit_exceeded or test
	Title     string  `json:"title"`
	Text      string  `json:"text"`
	Pool      string  `json:"pool,omitempty"`
	Bucket    string  `json:"bucket,omitempty"`
	Remaining float64 `json:"remaining"`
	Threshold float64 `json:"threshold,omitempty"`
	User      string  `json:"user,omitempty"`  // who exceeded a limit
	Used      float64 `json:"used,omitempty"`  // their share of the quota
	Limit     float64 `json:"limit,omitempty"` // in percent, like the threshold
	ResetAt   string  `json:"reset_at,omitempty"`
	Time      string  `json:"time"`

	PoolID int64 `json:"pool_id,omitempty"` // only while the message waits
}

// kinds shape a message for the service behind the address.
var kinds = map[string]func(m message, u *url.URL) (body any, err error){
	"json": func(m message, _ *url.URL) (any, error) { return m, nil },
	"feishu": func(m message, _ *url.URL) (any, error) {
		return map[string]any{"msg_type": "text", "content": map[string]string{"text": m.Title + "\n" + m.Text}}, nil
	},
	"dingtalk": textMessage,
	"wecom":    textMessage,
	"slack": func(m message, _ *url.URL) (any, error) {
		return map[string]string{"text": m.Title + "\n" + m.Text}, nil
	},
	"discord": func(m message, _ *url.URL) (any, error) {
		return map[string]string{"content": "**" + m.Title + "**\n" + m.Text}, nil
	},
	"bark": func(m message, _ *url.URL) (any, error) {
		return map[string]string{"title": m.Title, "body": m.Text, "group": "agy-meter"}, nil
	},
	"telegram": func(m message, u *url.URL) (any, error) {
		q := u.Query()
		chat := q.Get("chat_id")
		if chat == "" {
			return nil, bad("Telegram 地址需要带 chat_id，例如 https://api.telegram.org/bot<令牌>/sendMessage?chat_id=<会话>")
		}
		q.Del("chat_id")
		u.RawQuery = q.Encode()
		return map[string]string{"chat_id": chat, "text": m.Title + "\n" + m.Text}, nil
	},
	"ntfy": func(m message, u *url.URL) (any, error) {
		q := u.Query()
		q.Set("title", m.Title) // a header could not carry Chinese text
		u.RawQuery = q.Encode()
		return m.Text, nil
	},
}

func textMessage(m message, _ *url.URL) (any, error) {
	return map[string]any{"msgtype": "text", "text": map[string]string{"content": m.Title + "\n" + m.Text}}, nil
}

/* ---------- where messages may go ---------- */

// blocked lists networks that a sub-user must not make this server talk to. The
// server usually sits in a private network that the sub-user has no access to.
// 198.18.0.0/15 is left out on purpose: proxies with fake DNS use it for real sites.
var blocked = func() (out []netip.Prefix) {
	for _, p := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.168.0.0/16", "224.0.0.0/3", "::/127", "fc00::/7", "fe80::/10", "ff00::/8", "64:ff9b::/96", "2002::/16"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return
}()

var errPrivate = errors.New("子用户不能推送到内网地址")

func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	for _, p := range blocked {
		if p.Contains(ip) {
			return errPrivate
		}
	}
	return nil
}

// newSender checks the address when connecting, after the name was resolved, so a
// name that later points elsewhere does not get around it. Redirects are not followed
// and proxies from the environment are not used, for the same reason.
func newSender(control func(string, string, syscall.RawConn) error) *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 10 * time.Second, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type notifier struct {
	s      *Server
	any    *http.Client // for administrators
	public *http.Client // for sub-users
	wake   chan struct{}
	mu     sync.Mutex
}

func newNotifier(s *Server) *notifier {
	return &notifier{s: s, any: newSender(nil), public: newSender(publicOnly), wake: make(chan struct{}, 1)}
}

func (n *notifier) send(ctx context.Context, h *webhook, admin bool, m message) error {
	u, err := url.Parse(h.URL)
	if err != nil {
		return errors.New("地址无效")
	}
	body, err := kinds[h.Kind](m, u)
	if err != nil {
		return err
	}
	b, ctype := []byte(nil), "application/json; charset=utf-8"
	if text, ok := body.(string); ok {
		b, ctype = []byte(text), "text/plain; charset=utf-8"
	} else if b, err = json.Marshal(body); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if err != nil {
		return errors.New("地址无效")
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("User-Agent", "agy-meter")
	c := n.public
	if admin {
		c = n.any
	}
	res, err := c.Do(req)
	if err != nil {
		if errors.Is(err, errPrivate) {
			return errPrivate
		}
		if !admin { // details would describe the private network, such as its name servers
			return errors.New("无法连接到该地址")
		}
		var ue *url.Error // its text repeats the address, which contains secrets
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("无法连接：%w", err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("对方返回 HTTP %d", res.StatusCode)
	}
	// Feishu, DingTalk and WeCom answer 200 even when they reject a message.
	var r struct {
		Code    *int `json:"code"`
		ErrCode *int `json:"errcode"`
	}
	if h.Kind == "feishu" || h.Kind == "dingtalk" || h.Kind == "wecom" {
		if json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<16)).Decode(&r) == nil {
			for _, c := range []*int{r.Code, r.ErrCode} {
				if c != nil && *c != 0 {
					return fmt.Errorf("对方拒绝了消息，错误码 %d", *c)
				}
			}
		}
	}
	return nil
}

/* ---------- when to send ---------- */

func bucketName(family, window string) string {
	f := map[string]string{"gemini": "Gemini", "3p": "Claude/GPT"}[family]
	w := map[string]string{"weekly": "每周", "5h": "5 小时"}[window]
	return cmp.Or(f, family) + " " + cmp.Or(w, window)
}

func until(d time.Duration) string {
	d = d.Round(time.Minute)
	days, h, m := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	switch {
	case days > 0:
		return fmt.Sprintf("%d 天 %d 小时", days, h)
	case h > 0:
		return fmt.Sprintf("%d 小时 %d 分", h, m)
	}
	return fmt.Sprintf("%d 分钟", max(m, 1))
}

func percent(x float64) string {
	return strconv.FormatFloat(float64(int(x*1000+.5))/10, 'f', -1, 64) + "%"
}

// beyond writes a share that exceeds a limit, with as many digits as it takes to see that.
func beyond(x, limit float64) string {
	for scale := 10.; ; scale *= 10 {
		if y := math.Round(x*100*scale) / scale; y > limit || scale > 1e4 {
			return strconv.FormatFloat(y, 'f', -1, 64) + "%"
		}
	}
}

// evaluate compares all webhooks with the current gauges. Each threshold fires once
// per quota window; crossing several at once sends one message, for the lowest.
// Limits take longer to judge than gauges and can wait for the next minute.
func (n *notifier) evaluate(ctx context.Context, limits bool) {
	if err := n.check(ctx, limits); err != nil && ctx.Err() == nil {
		n.s.log.Printf("检查额度推送：%v", err)
	}
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (n *notifier) check(ctx context.Context, limits bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.s.settleResets(ctx); err != nil {
		return err
	}
	hooks, err := n.s.webhooks(ctx, `w.active=1`)
	if err != nil || len(hooks) == 0 {
		return err
	}
	now, loc := n.s.now(), n.s.location(ctx)
	views, theirs := map[int64]*poolView{}, map[int64][]*limited{}
	for _, h := range hooks {
		view := views[h.user]
		if view == nil {
			v, err := n.s.viewer(ctx, h.user)
			if err != nil {
				return err
			}
			if !v.Active || !v.may(rights{Quota: true}) {
				continue // the permission may have been taken away since
			}
			if view, err = n.s.poolsFor(ctx, v, false); err != nil {
				return err
			}
			views[h.user] = view
			if limits {
				if theirs[h.user], err = n.s.limitsOf(ctx, v); err != nil {
					return err
				}
			}
		}
		for _, l := range theirs[h.user] {
			if h.OnLimit && l.known && h.watches(l.Pool, l.Bucket) {
				if err := n.report(ctx, h, l, now, loc); err != nil {
					return err
				}
			}
		}
		for _, p := range view.Pools {
			if p.SameAs != 0 { // announced once, not per member
				continue
			}
			for _, g := range p.Gauges {
				if h.watches(p.ID, g.Bucket) {
					if err := n.judge(ctx, h, p, g, now, loc); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// judge handles one gauge for one webhook. Callers hold n.mu, so two reports arriving
// together cannot announce the same thing twice.
func (n *notifier) judge(ctx context.Context, h *webhook, p *pool, g *gauge, now time.Time, loc *time.Location) error {
	var level float64
	var reset int64
	err := n.s.db.QueryRowContext(ctx, `SELECT level,reset_at FROM webhook_state WHERE webhook_id=? AND pool_id=? AND bucket=?`, h.ID, p.ID, g.Bucket).Scan(&level, &reset)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	fired := err == nil
	over := fired && (reset <= now.Unix() || (g.ResetAt != 0 && g.ResetAt-reset > 120))
	hit := -1.0
	if g.ResetAt != 0 {
		for _, t := range h.Thresholds {
			if g.Remaining*100 <= t+1e-9 && (hit < 0 || t < hit) {
				hit = t
			}
		}
	}
	low := hit >= 0 && (!fired || over || hit < level)
	if !over && !low {
		return nil
	}
	var out []message
	if over && h.OnReset {
		out = append(out, message{Event: "quota_reset", Title: "额度已重置：" + p.Name, Text: bucketName(g.Family, g.Window) + "额度已重置，目前剩余 " + percent(g.Remaining) + "。"})
	}
	if low {
		at := time.Unix(g.ResetAt, 0)
		title := "额度偏低：" + p.Name
		if g.Remaining < .0005 {
			title = "额度已用完：" + p.Name
		}
		out = append(out, message{Event: "quota_low", Title: title, Threshold: hit, ResetAt: at.UTC().Format(time.RFC3339),
			Text: fmt.Sprintf("%s额度剩余 %s，将在 %s后重置（%s）。", bucketName(g.Family, g.Window), percent(g.Remaining), until(at.Sub(now)), at.In(loc).Format("1月2日 15:04"))})
	}
	return n.s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM webhook_state WHERE webhook_id=? AND pool_id=? AND bucket=?`, h.ID, p.ID, g.Bucket); err != nil {
			return err
		}
		if low {
			if _, err := tx.Exec(`INSERT INTO webhook_state VALUES(?,?,?,?,?)`, h.ID, p.ID, g.Bucket, hit, g.ResetAt); err != nil {
				return err
			}
		}
		for _, m := range out {
			m.Pool, m.PoolID, m.Bucket, m.Remaining = p.Name, p.ID, g.Bucket, g.Remaining
			if err := post(tx, h, m, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// report tells a webhook that a limit is exceeded, once a week. That is forgotten when it turns
// out not to be, because the limit was raised or the quota is worth more than it seemed.
func (n *notifier) report(ctx context.Context, h *webhook, l *limited, now time.Time, loc *time.Location) error {
	const which = ` WHERE webhook_id=? AND pool_id=? AND user_id=? AND bucket=?`
	var began int64
	err := n.s.db.QueryRowContext(ctx, `SELECT began FROM limit_state`+which, h.ID, l.Pool, l.User, l.Bucket).Scan(&began)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A week begins at least seven days after the one before. Until there is a reading, the start
	// is only known to be no earlier.
	told := err == nil && abs(l.From-began) < 7*86400-600
	if !l.Over && (!told || abs(l.From-began) > 120) || l.Over && told && l.From == began {
		return nil
	}
	return n.s.tx(ctx, func(tx *sql.Tx) error {
		if !l.Over {
			_, err := tx.Exec(`DELETE FROM limit_state`+which, h.ID, l.Pool, l.User, l.Bucket)
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO limit_state VALUES(?,?,?,?,?)`, h.ID, l.Pool, l.User, l.Bucket, l.From); err != nil || told {
			return err
		}
		m := message{Event: "limit_exceeded", Title: "超出周额度上限：" + l.Name, Pool: l.PoolName, PoolID: l.Pool, Bucket: l.Bucket, Remaining: l.Remaining, User: l.Name, Used: l.Used, Limit: l.Limit,
			Text: fmt.Sprintf("%s已使用「%s」%s额度的 %s，超过了 %s%% 的上限。", l.Name, l.PoolName, bucketName(l.Family, l.Window), beyond(l.Used, l.Limit), strconv.FormatFloat(l.Limit, 'f', -1, 64))}
		if at := time.Unix(l.ResetAt, 0); l.ResetAt > 0 {
			m.ResetAt = at.UTC().Format(time.RFC3339)
			m.Text += fmt.Sprintf("额度将在 %s后重置（%s）。", until(at.Sub(now)), at.In(loc).Format("1月2日 15:04"))
		}
		return post(tx, h, m, now)
	})
}

// post puts a message into the queue.
func post(tx *sql.Tx, h *webhook, m message, now time.Time) error {
	m.Time = now.Format(time.RFC3339)
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO deliveries(webhook_id,message,next_at) VALUES(?,?,?)`, h.ID, string(b), now.Unix())
	return err
}

// run delivers messages and notices windows that end without a new reading.
func (n *notifier) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		n.deliver(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.evaluate(ctx, true)
		case <-n.wake:
		}
	}
}

func (n *notifier) deliver(ctx context.Context) {
	for ctx.Err() == nil {
		var id, hook int64
		var tries int
		var text string
		now := n.s.now()
		err := n.s.db.QueryRowContext(ctx, `SELECT id,webhook_id,message,tries FROM deliveries WHERE next_at<=? ORDER BY id LIMIT 1`, now.Unix()).Scan(&id, &hook, &text, &tries)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			n.s.log.Print(err)
			return
		}
		drop := func() { n.s.db.ExecContext(ctx, `DELETE FROM deliveries WHERE id=?`, id) }
		hs, err := n.s.webhooks(ctx, `w.id=?`, hook)
		var m message
		if err != nil || len(hs) == 0 || !hs[0].Active || json.Unmarshal([]byte(text), &m) != nil {
			drop()
			continue
		}
		v, err := n.s.viewer(ctx, hs[0].user)
		if err != nil {
			return
		}
		allowed, err := n.mayKnow(ctx, v, m)
		if err != nil {
			return
		}
		if !allowed {
			drop()
			continue
		}
		m.PoolID = 0
		err = n.send(ctx, hs[0], v.Admin, m)
		if ctx.Err() != nil {
			return
		}
		n.record(ctx, hook, err)
		if tries++; err == nil || tries >= retryPending || errors.Is(err, errPrivate) {
			_, err = n.s.db.ExecContext(ctx, `DELETE FROM deliveries WHERE id=?`, id)
		} else {
			_, err = n.s.db.ExecContext(ctx, `UPDATE deliveries SET tries=?, next_at=? WHERE id=?`, tries, now.Add(time.Minute<<(2*(tries-1))).Unix(), id)
		}
		if err != nil {
			n.s.log.Print(err)
			return
		}
	}
}

// mayKnow reports whether somebody still has the right to get a message, which may have waited for
// more than an hour. A pool that is gone was merged into another one.
func (n *notifier) mayKnow(ctx context.Context, v *Viewer, m message) (bool, error) {
	want := rights{Quota: true, Usage: m.Event == "limit_exceeded"}
	if !v.Active || !v.may(want) {
		return false, nil
	}
	g, err := n.s.sight(ctx, v)
	if err != nil {
		return false, err
	}
	in := func(a *account) bool { return a.Pool == m.PoolID }
	return !slices.ContainsFunc(g.sorted, in) || slices.ContainsFunc(g.sorted, func(a *account) bool { return in(a) && g.account(a.ID, want) }), nil
}

func (n *notifier) record(ctx context.Context, id int64, err error) {
	text := ""
	if err != nil {
		text = clip(err.Error(), 200)
	}
	if _, e := n.s.db.ExecContext(ctx, `UPDATE webhooks SET last_at=?, last_error=?, failures=CASE WHEN ?='' THEN 0 ELSE failures+1 END,
		active=CASE WHEN ?<>'' AND failures+1>=? THEN 0 ELSE active END WHERE id=?`, n.s.now().Unix(), text, text, text, giveUpAfter, id); e != nil {
		n.s.log.Print(e)
	}
}

/* ---------- settings ---------- */

func (s *Server) webhooks(ctx context.Context, where string, args ...any) ([]*webhook, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT w.id,w.user_id,w.name,w.kind,w.url,w.thresholds,w.on_reset,coalesce(l.wanted,0),w.buckets,w.pools,w.active,w.last_at,w.last_error
		FROM webhooks w LEFT JOIN webhook_limits l ON l.webhook_id=w.id WHERE `+where+` ORDER BY w.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*webhook{}
	for rows.Next() {
		h := new(webhook)
		var th, bs, ps string
		if err := rows.Scan(&h.ID, &h.user, &h.Name, &h.Kind, &h.URL, &th, &h.OnReset, &h.OnLimit, &bs, &ps, &h.Active, &h.LastAt, &h.LastError); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(th), &h.Thresholds), json.Unmarshal([]byte(bs), &h.Buckets), json.Unmarshal([]byte(ps), &h.Pools)); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// watches reports whether a webhook is about this window of a pool.
func (h *webhook) watches(pool int64, bucket string) bool {
	return (len(h.Pools) == 0 || slices.Contains(h.Pools, pool)) && (len(h.Buckets) == 0 || slices.Contains(h.Buckets, bucket))
}

// hideURL keeps the host only: these addresses contain tokens.
func hideURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/…"
}

func (h *webhook) validate() error {
	var err error
	if h.Name, err = cleanName(h.Name); err != nil {
		return err
	}
	if kinds[h.Kind] == nil {
		return bad("不支持的推送类型")
	}
	u, err := url.Parse(strings.TrimSpace(h.URL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || len(h.URL) > 2000 {
		return bad("推送地址需要以 https:// 或 http:// 开头")
	}
	h.URL = u.String()
	if _, err := kinds[h.Kind](message{}, u); err != nil {
		return err
	}
	seen := map[float64]bool{}
	th := []float64{}
	for _, t := range h.Thresholds {
		if !(t >= 0 && t < 100) {
			return bad("提醒阈值需要在 0 到 99 之间")
		}
		if !seen[t] {
			seen[t] = true
			th = append(th, t)
		}
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(th)))
	h.Thresholds = th
	if len(th) > 10 || len(h.Buckets) > 20 || len(h.Pools) > 200 {
		return bad("条件过多")
	}
	week := len(h.Buckets) == 0 || slices.ContainsFunc(h.Buckets, func(b string) bool { return strings.HasSuffix(b, weekly) })
	if len(th) == 0 && !(h.OnLimit && week) {
		return bad("至少设置一个提醒阈值")
	}
	return nil
}

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if v.preview {
		return errForbidden // where someone wants their messages is their own business
	}
	hs, err := s.webhooks(r.Context(), `w.user_id=?`, v.ID)
	if err != nil {
		return err
	}
	for _, h := range hs {
		h.URL = hideURL(h.URL)
	}
	return reply(w, hs)
}

// saveWebhook creates or changes one of the caller's own webhooks.
func (s *Server) saveWebhook(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	if !v.may(rights{Quota: true}) {
		return errForbidden
	}
	ctx := r.Context()
	h := &webhook{Active: true}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id != 0 {
		hs, err := s.webhooks(ctx, `w.id=? AND w.user_id=?`, id, v.ID)
		if err != nil {
			return err
		}
		if len(hs) == 0 {
			return errMissing
		}
		h = hs[0]
	}
	old := h.URL
	if err := decode(r, h); err != nil {
		return err
	}
	if old != "" && (h.URL == "" || h.URL == hideURL(old)) {
		h.URL = old // the form only ever sees the shortened address
	}
	if err := h.validate(); err != nil {
		return err
	}
	text := func(x any) string { b, _ := json.Marshal(x); return string(b) }
	if h.Buckets == nil {
		h.Buckets = []string{}
	}
	if h.Pools == nil {
		h.Pools = []int64{}
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if id == 0 {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM webhooks WHERE user_id=?`, v.ID).Scan(&n); err != nil {
				return err
			}
			if n >= maxWebhooks {
				return bad("最多创建 %d 个推送", maxWebhooks)
			}
			res, err := tx.Exec(`INSERT INTO webhooks(user_id,name,kind,url,thresholds,on_reset,buckets,pools,active) VALUES(?,?,?,?,?,?,?,?,?)`,
				v.ID, h.Name, h.Kind, h.URL, text(h.Thresholds), h.OnReset, text(h.Buckets), text(h.Pools), h.Active)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO webhook_limits VALUES(?,?)`, id, h.OnLimit)
			return err
		}
		if _, err := tx.Exec(`UPDATE webhooks SET name=?,kind=?,url=?,thresholds=?,on_reset=?,buckets=?,pools=?,active=?,failures=0,last_error='' WHERE id=?`,
			h.Name, h.Kind, h.URL, text(h.Thresholds), h.OnReset, text(h.Buckets), text(h.Pools), h.Active, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO webhook_limits VALUES(?,?)`, id, h.OnLimit); err != nil {
			return err
		}
		for _, table := range []string{"webhook_state", "limit_state"} {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE webhook_id=?`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.hooks.evaluate(ctx, true)
	return reply(w, map[string]int64{"id": id})
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	res, err := s.db.ExecContext(r.Context(), `DELETE FROM webhooks WHERE id=? AND user_id=?`, r.PathValue("id"), v.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errMissing
	}
	return reply(w, map[string]bool{"ok": true})
}

func (s *Server) testWebhook(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	now, key := s.now(), fmt.Sprintf("hook|%d", v.ID)
	if s.tries.wait(now, key) > 0 {
		return &fail{http.StatusTooManyRequests, "测试过于频繁，请稍后再试"}
	}
	hs, err := s.webhooks(r.Context(), `w.id=? AND w.user_id=?`, r.PathValue("id"), v.ID)
	if err != nil {
		return err
	}
	if len(hs) == 0 {
		return errMissing
	}
	s.tries.fail(now, key, 10) // counts attempts, not failures
	err = s.hooks.send(r.Context(), hs[0], v.Admin, message{Event: "test", Title: "测试推送", Text: "收到这条消息，说明额度提醒已经可以送达。", Time: now.Format(time.RFC3339)})
	s.hooks.record(r.Context(), hs[0].ID, err)
	if err != nil {
		return bad("推送失败：%v", err)
	}
	return reply(w, map[string]bool{"ok": true})
}
