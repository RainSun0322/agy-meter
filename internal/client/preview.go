package client

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"agy-meter/internal/agydb"
	"agy-meter/internal/api"
)

// Preview builds what would be reported, without storing or sending anything. It also
// works before the device is enrolled.
func Preview(ctx context.Context) (*api.Report, error) {
	cfg, err := LoadConfig()
	if errors.Is(err, ErrNotEnrolled) {
		cfg = &Config{Salt: make([]byte, 32)}
		rand.Read(cfg.Salt)
	} else if err != nil {
		return nil, err
	}
	rep := &api.Report{Schema: api.Schema, SentAt: time.Now().Unix(), Client: api.Client{Version: api.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}}
	seen := map[string]bool{}
	log := filepath.Join(os.TempDir(), "agy-meter-scan.log")
	defer os.Remove(log)
	homes := findHomes(cfg, log)
	for _, h := range homes {
		var files []string
		for _, dir := range h.dirs {
			found, _ := filepath.Glob(filepath.Join(dir, "*.db"))
			files = append(files, found...)
		}
		for _, f := range files {
			calls, _, err := agydb.NewReader().Read(f)
			if err != nil {
				if !errors.Is(err, agydb.ErrForeign) {
					rep.Problem = err.Error()
				}
				continue
			}
			for _, c := range calls {
				if id := cfg.callID(c.ID); !seen[id] {
					seen[id] = true
					rep.Usage = append(rep.Usage, api.Call{ID: id, TS: c.Time.Unix(), Model: c.Model, Label: c.Label, Input: c.Input,
						CacheRead: c.CacheRead, CacheWrite: c.CacheWrite, Output: c.Output, Thinking: c.Thinking, App: h.appOf(c.Origin)})
				}
			}
		}
	}
	sort.Slice(rep.Usage, func(i, j int) bool { return rep.Usage[i].TS < rep.Usage[j].TS })
	asked := map[string]bool{}
	for _, h := range homes {
		email, err := h.account(ctx, true)
		if err != nil {
			continue
		}
		key := cfg.AccountKey(email)
		if asked[key] {
			continue
		}
		asked[key] = true
		rep.Accounts = append(rep.Accounts, api.Account{Key: key, Email: MaskEmail(email), Current: true})
		if rs, err := h.usage(ctx); err == nil {
			for i := range rs {
				rs[i].Acct = key
			}
			rep.Quota = append(rep.Quota, rs...)
		}
	}
	return rep, nil
}
