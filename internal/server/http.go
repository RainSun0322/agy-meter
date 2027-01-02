package server

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"agy-meter/internal/api"
)

//go:embed web
var webFS embed.FS

//go:embed deploy/install.sh deploy/install.ps1
var deployFS embed.FS

// clientFS holds gzipped client programs, put there by build.sh.
//
//go:embed clients
var clientFS embed.FS

func reply(w http.ResponseWriter, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, err = w.Write(b)
	return err
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := d.Decode(v); err != nil {
		return bad("请求格式错误")
	}
	return nil
}

type handler func(http.ResponseWriter, *http.Request) error

type viewHandler func(http.ResponseWriter, *http.Request, *Viewer) error

func (s *Server) wrap(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := h(w, r)
		if err == nil {
			return
		}
		var f *fail
		if !errors.As(err, &f) {
			if r.Context().Err() == nil {
				s.log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			}
			f = &fail{http.StatusInternalServerError, "服务端内部错误，详情见日志"}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(f.status)
		json.NewEncoder(w).Encode(map[string]string{"error": f.msg})
	}
}

// view runs a handler for the signed-in user. Everyone can narrow what they see to one user,
// administrators also to one group. They can look at the panel as a sub-user sees it as well,
// but not change anything then.
func (s *Server) view(h viewHandler) http.HandlerFunc {
	return s.wrap(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("X-Panel", panelTag())
		v, err := s.session(r)
		if err != nil {
			return err
		}
		if as := r.URL.Query().Get("as"); as != "" {
			if !v.Admin || r.Method != http.MethodGet {
				return errForbidden
			}
			id, _ := strconv.ParseInt(as, 10, 64)
			if v, err = s.viewer(r.Context(), id); err != nil {
				return err
			}
			v.preview = true
		} else if v.Admin {
			v.group, _ = strconv.ParseInt(r.URL.Query().Get("group"), 10, 64)
		}
		v.user, _ = strconv.ParseInt(r.URL.Query().Get("user"), 10, 64)
		return h(w, r, v)
	})
}

func (s *Server) admin(h viewHandler) http.HandlerFunc {
	return s.view(func(w http.ResponseWriter, r *http.Request, v *Viewer) error {
		if !v.Admin {
			return errForbidden
		}
		return h(w, r, v)
	})
}

// me tells the panel what to offer.
func (s *Server) me(w http.ResponseWriter, r *http.Request, v *Viewer) error {
	g, err := s.sight(r.Context(), v)
	if err != nil {
		return err
	}
	users := []choice{} // that the pages can be narrowed to
	for id, name := range g.users(each...) {
		users = append(users, choice{id, name})
	}
	slices.SortFunc(users, func(a, b choice) int { return cmp.Compare(a.ID, b.ID) })
	out := map[string]any{"version": api.Version, "user": map[string]any{"id": v.ID, "username": v.Name, "admin": v.Admin}, "users": users, "dims": v.dims(),
		"cycles": v.may(rights{Usage: true, Quota: true}), "deploy": v.Deploy,
		"can": rights{v.may(rights{Usage: true}), v.may(rights{Quota: true}), v.may(rights{Accounts: true}), v.may(rights{Devices: true})}}
	if v.Admin {
		if out["groups"], err = s.groups(r.Context()); err != nil {
			return err
		}
	}
	return reply(w, out)
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	// For devices. A public proxy only needs to pass on these.
	m.HandleFunc("POST /v1/enroll", s.wrap(s.enroll))
	m.HandleFunc("POST /v1/ingest", s.wrap(s.ingest))
	m.HandleFunc("POST /v1/leave", s.wrap(s.leave))
	m.HandleFunc("GET /install.sh", s.wrap(s.script("deploy/install.sh", "text/x-shellscript")))
	m.HandleFunc("GET /install.ps1", s.wrap(s.script("deploy/install.ps1", "text/plain")))
	m.HandleFunc("GET /dl/{name}", s.wrap(s.clientFile))
	// For the panel.
	m.HandleFunc("POST /api/login", s.wrap(s.login))
	m.HandleFunc("POST /api/logout", s.wrap(s.logout))
	m.HandleFunc("POST /api/link", s.wrap(s.link))
	m.HandleFunc("POST /api/password", s.view(s.changePassword))
	m.HandleFunc("GET /api/me", s.view(s.me))
	m.HandleFunc("GET /api/usage", s.view(s.usage))
	m.HandleFunc("GET /api/spending", s.view(s.spending))
	m.HandleFunc("GET /api/pools", s.view(s.pools))
	m.HandleFunc("GET /api/alerts", s.view(s.alerts))
	m.HandleFunc("GET /api/devices", s.view(s.devices))
	m.HandleFunc("GET /api/accounts", s.view(s.accountList))
	m.HandleFunc("POST /api/deploy", s.view(s.deployCode))
	m.HandleFunc("GET /api/webhooks", s.view(s.listWebhooks))
	m.HandleFunc("POST /api/webhooks", s.view(s.saveWebhook))
	m.HandleFunc("PUT /api/webhooks/{id}", s.view(s.saveWebhook))
	m.HandleFunc("DELETE /api/webhooks/{id}", s.view(s.deleteWebhook))
	m.HandleFunc("POST /api/webhooks/{id}/test", s.view(s.testWebhook))
	for route, h := range map[string]viewHandler{
		"GET /api/admin/users": s.listUsers, "POST /api/admin/users": s.saveUser, "PUT /api/admin/users/{id}": s.saveUser, "DELETE /api/admin/users/{id}": s.deleteUser,
		"POST /api/admin/users/{id}/link": s.userLink, "POST /api/admin/users/{id}/deploy": s.deployCode, "DELETE /api/admin/users/{id}/deploy": s.revokeCode,
		"POST /api/admin/groups": s.saveGroup, "PUT /api/admin/groups/{id}": s.saveGroup, "DELETE /api/admin/groups/{id}": s.deleteGroup,
		"PUT /api/admin/devices/{id}": s.saveDevice, "DELETE /api/admin/devices/{id}": s.deleteDevice,
		"PUT /api/admin/accounts/{id}": s.saveAccount, "PUT /api/admin/pools/{id}": s.savePool, "GET /api/admin/odd": s.odd,
		"GET /api/admin/resets": s.listResets, "PUT /api/admin/resets": s.saveReset,
		"GET /api/admin/settings": s.getSettings, "PUT /api/admin/settings": s.saveSettings,
		"GET /api/admin/imports": s.listImports, "POST /api/admin/imports": s.saveImport, "DELETE /api/admin/imports/{id}": s.undoImport,
		"GET /api/admin/prices": s.listPrices, "PUT /api/admin/prices": s.savePrice, "POST /api/admin/prices/refresh": s.refreshNow,
	} {
		m.HandleFunc(route, s.admin(h))
	}
	m.HandleFunc("/api/", s.wrap(func(http.ResponseWriter, *http.Request) error { return errMissing }))
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	files, _ := fs.Sub(webFS, "web")
	static := http.FileServerFS(files)
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", `"`+panelTag()+`"`)
		static.ServeHTTP(w, r)
	})
	// Browsers say where a request comes from; other sites must not act for the user.
	guard := http.NewCrossOriginProtection()
	h := guard.Handler(m)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

// panelTag tells one release of the panel from another. A page that is still open after an
// upgrade notices by it that its own files are out of date.
var panelTag = sync.OnceValue(func() string {
	h := sha256.New()
	fs.WalkDir(webFS, "web", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := webFS.ReadFile(p)
			h.Write(b)
		}
		return nil
	})
	return api.Version + "-" + hex.EncodeToString(h.Sum(nil)[:6])
})

// base is the address under which this server is reached from outside.
func (s *Server) base(r *http.Request) string {
	if s.cfg.Public != "" {
		return strings.TrimRight(s.cfg.Public, "/")
	}
	scheme, host := "http", r.Host
	if s.https(r) {
		scheme = "https"
	}
	if h := r.Header.Get("X-Forwarded-Host"); h != "" && s.viaProxy(r) {
		host = h
	}
	return scheme + "://" + host
}

/* ---------- client programs ---------- */

// clientVersion is that of the embedded programs. They keep the version of the release that
// changed them last, so that nobody updates for nothing. Set by build.sh, like api.Version.
var clientVersion string

func offered() string { return cmp.Or(clientVersion, api.Version) }

// older compares versions like 0.2.3. Anything else, such as a build without a version, has to
// be the same.
func older(version, than string) bool {
	numbers := func(s string) (out []int) {
		for _, x := range strings.Split(s, ".") {
			n, err := strconv.Atoi(x)
			if err != nil {
				return nil
			}
			out = append(out, n)
		}
		return
	}
	a, b := numbers(version), numbers(than)
	if a == nil || b == nil {
		return version != than
	}
	return slices.Compare(a, b) < 0
}

type clientBuilds struct {
	files map[string]api.File
	data  map[string][]byte // gzipped, by file name
	size  map[string]int64  // unpacked
}

// builds reads the embedded programs once. Targets are named like linux-amd64. The offline programs are
// only there to be downloaded; nothing installs or updates them.
var builds = sync.OnceValue(func() (b clientBuilds) {
	b.files, b.data, b.size = map[string]api.File{}, map[string][]byte{}, map[string]int64{}
	es, _ := clientFS.ReadDir("clients")
	for _, e := range es {
		name, ok := strings.CutSuffix(e.Name(), ".gz")
		if !ok {
			continue
		}
		z, _ := clientFS.ReadFile(path.Join("clients", e.Name()))
		r, err := gzip.NewReader(bytes.NewReader(z))
		if err != nil {
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, r)
		if err != nil {
			continue
		}
		b.data[name], b.size[name] = z, n
		if target := strings.TrimSuffix(strings.TrimPrefix(name, "agy-meter-"), ".exe"); !strings.HasPrefix(target, "offline-") {
			b.files[target] = api.File{SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}
		}
	}
	return
})

func (s *Server) clientFile(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	if name == "manifest.json" {
		return reply(w, api.Manifest{Version: offered(), Files: builds().files})
	}
	z, ok := builds().data[name]
	if !ok {
		return errMissing
	}
	g, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(builds().size[name], 10))
	io.Copy(w, g)
	return nil
}

func (s *Server) script(name, ctype string) handler {
	t := template.Must(template.ParseFS(deployFS, name))
	return func(w http.ResponseWriter, r *http.Request) error {
		base := s.base(r)
		if strings.ContainsAny(base, "'\"`$\\\r\n ") { // it ends up in a script
			return bad("无法确定服务端地址，请设置 -public-url")
		}
		var b bytes.Buffer
		if err := t.Execute(&b, map[string]any{"Server": base, "Files": builds().files, "Version": offered(), "AllowHTTP": s.cfg.AllowHTTP}); err != nil {
			return err
		}
		w.Header().Set("Content-Type", ctype+"; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, err := w.Write(b.Bytes())
		return err
	}
}

// Serve answers requests until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute, ErrorLog: s.log}
	go s.Run(ctx)
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ParseTrusted reads a comma separated list of addresses and networks.
func ParseTrusted(s string) (out []netip.Prefix, err error) {
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x == "" {
			continue
		}
		p, err := netip.ParsePrefix(x)
		if err != nil {
			a, err2 := netip.ParseAddr(x)
			if err2 != nil {
				return nil, err
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
