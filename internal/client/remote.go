package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"runtime"
	"strings"
	"time"

	"agy-meter/internal/api"
)

// StopFile asks a running background process to exit when it appears.
func StopFile() string { return file("stop") }

// Enroll registers this device. old is its present registration, or nil.
func Enroll(ctx context.Context, server, code, name string, old *Config) (*Config, error) {
	req := api.EnrollRequest{Code: code, Name: name, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: api.Version}
	if old != nil {
		h := sha256.Sum256([]byte(old.Token)) // the token itself is none of another server's business
		req.Previous = h[:]
	}
	var r api.EnrollReply
	if err := post(ctx, httpClient(), server+"/v1/enroll", "", req, &r); err != nil {
		return nil, err
	}
	if r.Token == "" || len(r.Salt) < 16 {
		return nil, fmt.Errorf("服务端的回复不完整")
	}
	return &Config{Server: server, Token: r.Token, Salt: r.Salt, Device: r.Device, Owner: r.Owner}, nil
}

// Ping checks that the server still accepts this device.
func Ping(ctx context.Context, cfg *Config) error {
	return post(ctx, httpClient(), cfg.Server+"/v1/ingest", cfg.Token, api.Report{Schema: api.Schema, SentAt: time.Now().Unix(),
		Client: api.Client{Version: api.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}}, new(api.Reply))
}

// Leave hands in what was not sent yet and gives up this device's place on the server. The
// background process must have ended.
func Leave(ctx context.Context) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if release, ok, err := lock(false); err == nil && ok {
		if q, err := OpenQueue(); err == nil {
			if d, err := newDaemon(cfg, q, io.Discard); err == nil {
				d.homes[0].apiKey = usesAPIKey()
				d.scan(ctx, time.Now(), true)
				sendAll(ctx, q, cfg, d.report(), true)
			}
			q.Close()
		}
		release()
	}
	return post(ctx, httpClient(), cfg.Server+"/v1/leave", cfg.Token, struct{}{}, new(struct{}))
}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c := httpClient()
	c.Timeout = 10 * time.Minute
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", path.Base(req.URL.Path), res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}

func FetchManifest(ctx context.Context, cfg *Config) (*api.Manifest, error) {
	b, err := get(ctx, cfg.Server+"/dl/manifest.json", 1<<20)
	if err != nil {
		return nil, err
	}
	m := new(api.Manifest)
	return m, json.Unmarshal(b, m)
}

func Download(ctx context.Context, cfg *Config, target string, f api.File) ([]byte, error) {
	name := "agy-meter-" + target
	if strings.HasPrefix(target, "windows") {
		name += ".exe"
	}
	b, err := get(ctx, cfg.Server+"/dl/"+name, f.Size+1)
	if err != nil {
		return nil, err
	}
	if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != f.SHA256 {
		return nil, fmt.Errorf("%s 校验失败，没有安装", name)
	}
	return b, nil
}
