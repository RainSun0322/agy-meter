package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	cookieName  = "agy_meter"
	sessionLife = 30 * 24 * time.Hour
	linkLife    = 72 * time.Hour
	codeLife    = 7 * 24 * time.Hour
	minPassword = 10
)

// fail is an error whose text may be shown to the caller.
type fail struct {
	status int
	msg    string
}

func (f *fail) Error() string { return f.msg }

func bad(format string, a ...any) error {
	return &fail{http.StatusBadRequest, fmt.Sprintf(format, a...)}
}

var (
	errLogin     = &fail{http.StatusUnauthorized, "请先登录"}
	errForbidden = &fail{http.StatusForbidden, "没有权限"}
	errMissing   = &fail{http.StatusNotFound, "不存在"}
)

func hashPassword(p string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	return base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(derive(p, salt))
}

// derive uses the OWASP minimum for argon2id, which suits a small server.
func derive(p string, salt []byte) []byte { return argon2.IDKey([]byte(p), salt, 2, 19*1024, 1, 32) }

func checkPassword(stored, p string) bool {
	salt64, want64, ok := strings.Cut(stored, "$")
	salt, err1 := base64.RawStdEncoding.DecodeString(salt64)
	want, err2 := base64.RawStdEncoding.DecodeString(want64)
	if !ok || err1 != nil || err2 != nil {
		derive(p, make([]byte, 16)) // unknown users take as long as known ones
		return false
	}
	return subtle.ConstantTimeCompare(derive(p, salt), want) == 1
}

func validPassword(p string) error {
	if utf8.RuneCountInString(p) < minPassword {
		return bad("密码至少 %d 个字符", minPassword)
	}
	if len(p) > 1024 {
		return bad("密码过长")
	}
	return nil
}

// limiter slows down guessing. Keys include the address, so nobody can lock out
// someone else by failing on purpose.
type limiter struct {
	sync.Mutex
	m map[string]*attempts
}

type attempts struct {
	fails int
	until time.Time
	last  time.Time
}

func newLimiter() *limiter { return &limiter{m: map[string]*attempts{}} }

func (l *limiter) wait(now time.Time, keys ...string) time.Duration {
	l.Lock()
	defer l.Unlock()
	var d time.Duration
	for _, k := range keys {
		if a := l.m[k]; a != nil {
			d = max(d, a.until.Sub(now))
		}
	}
	return d
}

func (l *limiter) fail(now time.Time, key string, free int) {
	l.Lock()
	defer l.Unlock()
	if len(l.m) > 10000 {
		for k, a := range l.m {
			if now.Sub(a.last) > time.Hour {
				delete(l.m, k)
			}
		}
	}
	a := l.m[key]
	if a == nil || now.Sub(a.last) > time.Hour {
		a = &attempts{}
		l.m[key] = a
	}
	a.fails++
	a.last = now
	if over := a.fails - free; over >= 0 {
		a.until = now.Add(min(15*time.Minute, 15*time.Second<<min(over, 6)))
	}
}

func (l *limiter) reset(key string) {
	l.Lock()
	delete(l.m, key)
	l.Unlock()
}

// Viewer is who is looking, and what they may see.
type Viewer struct {
	ID       int64   `json:"id"`
	Name     string  `json:"username"`
	Admin    bool    `json:"admin"`
	Group    int64   `json:"group"`
	Scope    string  `json:"scope"`
	Groups   []int64 `json:"scope_groups"`
	Usage    bool    `json:"see_usage"`
	Quota    bool    `json:"see_quota"`
	Accounts bool    `json:"see_accounts"`
	Devices  bool    `json:"see_devices"`
	Deploy   bool    `json:"can_deploy"`
	Limit    int     `json:"device_limit"`
	Active   bool    `json:"active"`

	filter  int64 // group chosen by an administrator, 0 for all
	preview bool  // an administrator looking at the panel as this user
}

const viewerCols = `id,username,admin,group_id,scope,scope_groups,see_usage,see_quota,see_accounts,see_devices,can_deploy,device_limit,active`

func scanViewer(row interface{ Scan(...any) error }, extra ...any) (*Viewer, error) {
	v, groups := new(Viewer), ""
	err := row.Scan(append([]any{&v.ID, &v.Name, &v.Admin, &v.Group, &v.Scope, &groups, &v.Usage, &v.Quota, &v.Accounts, &v.Devices, &v.Deploy, &v.Limit, &v.Active}, extra...)...)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(groups), &v.Groups); err != nil {
		return nil, err
	}
	if v.Admin {
		v.Scope, v.Usage, v.Quota, v.Accounts, v.Devices, v.Deploy, v.Active = "all", true, true, true, true, true, true
	}
	return v, nil
}

func (s *Server) viewer(ctx context.Context, id int64) (*Viewer, error) {
	v, err := scanViewer(s.db.QueryRowContext(ctx, `SELECT `+viewerCols+` FROM users WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errMissing
	}
	return v, err
}

// visible is the only place that decides which data someone gets. Every query over
// devices d joined with their owners o must include it.
func (v *Viewer) visible() (cond string, args []any) {
	const group = `coalesce(d.group_id, o.group_id)`
	switch {
	case v.Admin && v.filter != 0:
		return group + `=?`, []any{v.filter}
	case v.Admin || v.Scope == "all":
		return `1=1`, nil
	case v.Scope == "own":
		return `d.user_id=?`, []any{v.ID}
	case v.Scope == "group":
		return group + `=?`, []any{v.Group}
	case v.Scope == "groups" && len(v.Groups) > 0:
		for _, g := range v.Groups {
			args = append(args, g)
		}
		return group + ` IN (` + marks(len(args)) + `)`, args
	}
	return `1=0`, nil
}

// session resolves the cookie to a user.
func (s *Server) session(r *http.Request) (*Viewer, error) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil, errLogin
	}
	var id, expires int64
	now := s.now()
	err = s.db.QueryRowContext(r.Context(), `SELECT user_id, expires_at FROM sessions WHERE id=?`, digest(c.Value)).Scan(&id, &expires)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && expires < now.Unix()) {
		return nil, errLogin
	}
	if err != nil {
		return nil, err
	}
	v, err := s.viewer(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if !v.Active {
		return nil, errLogin
	}
	return v, nil
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, user int64) error {
	token, id := secret()
	now := s.now()
	err := s.tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO sessions VALUES(?,?,?)`, id, user, now.Add(sessionLife).Unix()); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE users SET last_login_at=? WHERE id=?`, now.Unix(), user)
		return err
	})
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", MaxAge: int(sessionLife / time.Second), HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: s.https(r)})
	return nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Username, Password string }
	if err := decode(r, &in); err != nil {
		return err
	}
	now, ip := s.now(), s.clientIP(r).String()
	byIP, byUser := "login|"+ip, "login|"+ip+"|"+strings.ToLower(in.Username)
	if d := s.tries.wait(now, byIP, byUser); d > 0 {
		return &fail{http.StatusTooManyRequests, fmt.Sprintf("尝试过于频繁，请 %d 秒后再试", int(d.Seconds())+1)}
	}
	var id int64
	var stored string
	var active, admin bool
	err := s.db.QueryRowContext(r.Context(), `SELECT id,password,active,admin FROM users WHERE username=?`, in.Username).Scan(&id, &stored, &active, &admin)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !checkPassword(stored, in.Password) || !(active || admin) {
		s.tries.fail(now, byIP, 20)
		s.tries.fail(now, byUser, 5)
		return &fail{http.StatusUnauthorized, "用户名或密码不正确"}
	}
	s.tries.reset(byUser)
	if err := s.startSession(w, r, id); err != nil {
		return err
	}
	return reply(w, map[string]bool{"ok": true})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(cookieName); err == nil {
		if _, err := s.db.ExecContext(r.Context(), `DELETE FROM sessions WHERE id=?`, digest(c.Value)); err != nil {
			return err
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.https(r)})
	return reply(w, map[string]bool{"ok": true})
}

// newLink creates a one-time link for choosing a password.
func (s *Server) newLink(ctx context.Context, user int64, keep bool) (string, error) {
	token, id := secret()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if !keep {
			if _, err := tx.Exec(`DELETE FROM links WHERE user_id=?`, user); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT INTO links VALUES(?,?,?)`, id, user, s.now().Add(linkLife).Unix())
		return err
	})
	return token, err
}

// Bootstrap returns a one-time token for the first administrator while none has a
// password, and "" afterwards. Links from earlier starts work until one of them is used.
func (s *Server) Bootstrap(ctx context.Context) (string, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE admin=1 AND password<>''`).Scan(&n); err != nil || n > 0 {
		return "", err
	}
	id, err := s.addUser(ctx, s.db, "admin", 1, true)
	if err != nil {
		if e := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE admin=1`).Scan(&id); e != nil {
			return "", err
		}
	}
	return s.newLink(ctx, id, true)
}

// ResetLink returns a one-time token for a user who lost the password.
func (s *Server) ResetLink(ctx context.Context, username string) (string, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE username=?`, username).Scan(&id); err != nil {
		return "", fmt.Errorf("没有用户 %q", username)
	}
	return s.newLink(ctx, id, false)
}

func (s *Server) addUser(ctx context.Context, q querier, name string, group int64, admin bool) (int64, error) {
	salt := make([]byte, 32)
	rand.Read(salt)
	limit := 3
	if admin {
		limit = 1000
	}
	res, err := q.ExecContext(ctx, `INSERT INTO users(username,group_id,admin,device_limit,salt,created_at) VALUES(?,?,?,?,?,?)`, name, group, admin, limit, salt, s.now().Unix())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, bad("用户名已存在")
		}
		if strings.Contains(err.Error(), "FOREIGN KEY") {
			return 0, bad("分组不存在")
		}
		return 0, err
	}
	return res.LastInsertId()
}

// link shows whom a one-time link belongs to, or uses it to set the password.
func (s *Server) link(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Token, Username, Password string }
	if err := decode(r, &in); err != nil {
		return err
	}
	now, key := s.now(), "link|"+s.clientIP(r).String()
	if s.tries.wait(now, key) > 0 {
		return &fail{http.StatusTooManyRequests, "尝试过于频繁，请稍后再试"}
	}
	var id, expires int64
	var name, old string
	var admin bool
	err := s.db.QueryRowContext(r.Context(), `SELECT u.id,u.username,u.password,u.admin,l.expires_at FROM links l JOIN users u ON u.id=l.user_id WHERE l.id=?`, digest(in.Token)).Scan(&id, &name, &old, &admin, &expires)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && expires < now.Unix()) {
		s.tries.fail(now, key, 20)
		return bad("链接无效或已过期，请重新获取")
	}
	if err != nil {
		return err
	}
	first := admin && old == ""
	if in.Password == "" {
		return reply(w, map[string]any{"username": name, "choose_name": first})
	}
	if err := validPassword(in.Password); err != nil {
		return err
	}
	if first && strings.TrimSpace(in.Username) != "" {
		if name, err = cleanName(in.Username); err != nil {
			return err
		}
	}
	if err := s.setPassword(r.Context(), id, name, in.Password); err != nil {
		return err
	}
	if err := s.startSession(w, r, id); err != nil {
		return err
	}
	return reply(w, map[string]bool{"ok": true})
}

// setPassword also ends all sessions and outstanding links of the user.
func (s *Server) setPassword(ctx context.Context, id int64, name, password string) error {
	hash := hashPassword(password)
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{`DELETE FROM sessions WHERE user_id=?`, `DELETE FROM links WHERE user_id=?`} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE users SET username=?, password=? WHERE id=?`, name, hash, id)
		return err
	})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	var in struct{ Old, New string }
	if err := decode(r, &in); err != nil {
		return err
	}
	now, key := s.now(), fmt.Sprintf("pw|%d", v.ID)
	if s.tries.wait(now, key) > 0 {
		return &fail{http.StatusTooManyRequests, "尝试过于频繁，请稍后再试"}
	}
	var stored string
	if err := s.db.QueryRowContext(r.Context(), `SELECT password FROM users WHERE id=?`, v.ID).Scan(&stored); err != nil {
		return err
	}
	if !checkPassword(stored, in.Old) {
		s.tries.fail(now, key, 5)
		return bad("当前密码不正确")
	}
	if err := validPassword(in.New); err != nil {
		return err
	}
	if err := s.setPassword(r.Context(), v.ID, v.Name, in.New); err != nil {
		return err
	}
	if err := s.startSession(w, r, v.ID); err != nil {
		return err
	}
	return reply(w, map[string]bool{"ok": true})
}

func cleanName(n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" || utf8.RuneCountInString(n) > 40 || strings.ContainsFunc(n, func(r rune) bool { return r < ' ' }) {
		return "", bad("名称需要 1 到 40 个字符")
	}
	return n, nil
}

// clientIP trusts forwarding headers only from the configured proxies.
func (s *Server) clientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip := ap.Addr().Unmap()
	if !s.trusted(ip) {
		return ip
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		h, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		if ip = h.Unmap(); !s.trusted(ip) {
			break
		}
	}
	return ip
}

func (s *Server) trusted(ip netip.Addr) bool {
	for _, p := range s.cfg.Trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) viaProxy(r *http.Request) bool {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && s.trusted(ap.Addr().Unmap())
}

func (s *Server) https(r *http.Request) bool {
	return r.TLS != nil || (s.viaProxy(r) && r.Header.Get("X-Forwarded-Proto") == "https")
}
