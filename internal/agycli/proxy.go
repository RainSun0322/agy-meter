package agycli

import (
	"net/http"
	"net/url"
	"strings"
)

// Client reaches Google the way agy itself does: through the proxy named in the environment,
// or else the one set in the system.
func Client() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		if u, err := http.ProxyFromEnvironment(r); u != nil || err != nil {
			return u, err
		}
		return parseProxy(systemProxy(), r.URL.Scheme)
	}
	return &http.Client{Transport: t}
}

// parseProxy reads the notation of Windows: one address for everything, or a list such as
// "http=127.0.0.1:7890;https=127.0.0.1:7890;socks=127.0.0.1:7891".
func parseProxy(s, scheme string) (*url.URL, error) {
	addr := strings.TrimSpace(s)
	if strings.Contains(s, "=") {
		by := map[string]string{}
		for _, p := range strings.Split(s, ";") {
			k, v, _ := strings.Cut(p, "=")
			by[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
		if addr = by[scheme]; addr == "" && by["socks"] != "" {
			addr = "socks5://" + by["socks"]
		}
	}
	if addr == "" {
		return nil, nil
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	return url.Parse(addr)
}

// fromScutil turns what `scutil --proxy` prints on macOS into the same notation.
func fromScutil(out string) string {
	v := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, x, ok := strings.Cut(line, " : "); ok {
			v[strings.TrimSpace(k)] = strings.TrimSpace(x)
		}
	}
	var list []string
	for _, p := range [][2]string{{"http", "HTTP"}, {"https", "HTTPS"}, {"socks", "SOCKS"}} {
		if v[p[1]+"Enable"] == "1" && v[p[1]+"Proxy"] != "" {
			list = append(list, p[0]+"="+v[p[1]+"Proxy"]+":"+v[p[1]+"Port"])
		}
	}
	return strings.Join(list, ";")
}
