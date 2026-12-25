package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"agy-meter/internal/api"
)

func itoa(n int) string { return strconv.Itoa(n) }

var errRevoked = errors.New("服务端拒绝了本设备的令牌（设备或子用户已停用）")

// uploader decides when to send.
type uploader struct {
	cfg   *Config
	every time.Duration // to leave between reports of new usage, as the server wishes
	sent  time.Time     // when the server last got something new
	next  time.Time     // the next sign of life, or attempt
	delay time.Duration
	woken bool
}

func httpClient() *http.Client {
	return &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // never carry the token to another address
	}}
}

func (u *uploader) wake() { u.woken = true }

// soon has the server contacted at once, unless it cannot be reached.
func (u *uploader) soon(now time.Time) {
	if u.delay == 0 {
		u.next = now
	}
}

// due reports whether to contact the server now, and whether with all that is waiting. New
// data goes out as often as the server wishes, a heartbeat in between says that the device is
// still there, and nothing happens before a failure's delay has passed.
func (u *uploader) due(now time.Time) (contact, all bool) {
	all = now.Sub(u.sent) >= max(10*time.Second, u.every)
	return u.woken && u.delay == 0 && all || !now.Before(u.next), all
}

func (u *uploader) ok(now time.Time, sent bool) {
	if u.delay, u.next = 0, now.Add(jitter(heartbeat)); sent {
		u.sent = now
	}
}

func (u *uploader) failed(now time.Time) {
	u.delay = min(max(5*time.Second, u.delay*2), 10*time.Minute)
	u.next = now.Add(jitter(u.delay))
}

func post(ctx context.Context, c *http.Client, url, token string, in, out any) error {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if err := json.NewEncoder(z).Encode(in); err != nil {
		return err
	}
	z.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "agy-meter/"+api.Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusUnauthorized && token != "" {
		return errRevoked
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("服务端返回 %s", res.Status)
	}
	return json.Unmarshal(b, out)
}

// CheckServer normalises the server address and, unless allowHTTP is set, refuses to send data in clear text
// over the public internet.
func CheckServer(ctx context.Context, raw string, allowHTTP bool) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("服务端地址无效：%q", raw)
	}
	if u.Scheme == "http" && !allowHTTP {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
		if err != nil {
			return "", err
		}
		for _, ip := range ips {
			if !private(ip.Unmap()) {
				return "", fmt.Errorf("%s 是公网地址，请使用 https。临时测试可以让服务端以 -allow-http 启动，再重新执行部署命令", u.Host)
			}
		}
	}
	return u.String(), nil
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10") // also used by Tailscale

func private(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip)
}
