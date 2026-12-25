package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"agy-meter/internal/agycli"
)

// What to do when every agy on the machine is too old to say who is signed in. The App brings
// none, and T3 Code keeps the one it was set up with, so this happens to people who have
// everything up to date. It is their decision, because either way takes 350 MB.
const (
	AgyUpdate  = "update"  // bring the command line version up to date, or install it
	AgyPrivate = "private" // keep a copy in the client's directory, just for asking
	AgyLater   = "later"   // leave everything as it is
)

const spareEvery = 24 * time.Hour

var spareDiskMB = 1000 // what has to be free

// spare carries out that decision in the background.
type spare struct {
	mu       sync.Mutex
	running  string // AgyUpdate or AgyPrivate
	share    float64
	err      error
	failures int
	next     time.Time // nothing before
	shown    int       // progress in the state file
	tidied   time.Time
	done     chan struct{}
}

func newSpare() *spare { return &spare{done: make(chan struct{}, 1)} }

func agyName() string {
	if runtime.GOOS == "windows" {
		return "agy.exe"
	}
	return "agy"
}

// spareAgy returns the client's own copy, or "".
func spareAgy() string {
	es, _ := os.ReadDir(file("agy"))
	var best []int
	found := ""
	for _, e := range es {
		var v []int
		for _, s := range strings.Split(e.Name(), ".") {
			n, err := strconv.Atoi(s)
			if err != nil {
				v = nil
				break
			}
			v = append(v, n)
		}
		if p := filepath.Join(file("agy"), e.Name(), agyName()); v != nil && slices.Compare(v, best) > 0 && exists(p) {
			best, found = v, p
		}
	}
	return found
}

// FetchAgy downloads the current release into the client's directory.
func FetchAgy(ctx context.Context, progress func(share float64)) (version string, err error) {
	c := agycli.Client()
	r, err := agycli.Latest(ctx, c)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(file("agy"), r.Version)
	path := filepath.Join(dir, agyName())
	if exists(path) {
		return "", fmt.Errorf("当前版本 %s 也无法查询", r.Version)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if mb := freeDiskMB(dir); mb >= 0 && mb < spareDiskMB {
		os.Remove(dir)
		return "", fmt.Errorf("磁盘剩余空间不足（需要 %d MB）", spareDiskMB)
	}
	err = r.Install(ctx, c, path, progress)
	// The first start can take long, because virus scanners read all of the program.
	if err == nil && (agycli.CLI{Path: path, Log: file("agy.log")}).Version(ctx) != r.Version {
		err = errors.New("程序无法在这台设备上运行")
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	es, _ := os.ReadDir(file("agy"))
	for _, e := range es {
		if e.Name() != r.Version {
			os.RemoveAll(filepath.Join(file("agy"), e.Name()))
		}
	}
	return r.Version, nil
}

// OldAgy lists where nobody can tell the account because every agy is too old, with the reason.
func OldAgy(ctx context.Context, cfg *Config) (out []AccountState) {
	for _, h := range findHomes(cfg, file("agy.log")) {
		if !h.inUse(time.Now()) {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		if _, err := h.account(ctx, false); h.needsNewer(err) {
			out = append(out, AccountState{Name: h.name, Note: err.Error()})
		}
		cancel()
	}
	return
}

// AnyAgy reports whether there is any agy on this machine.
func AnyAgy(cfg *Config) bool { return len(findHomes(cfg, file("agy.log"))[0].programs()) > 0 }

func (s *spare) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running != ""
}

// get does what the user chose, unless it is being done or was tried a short while ago.
func (s *spare) get(ctx context.Context, now time.Time, cfg *Config, log *log.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running != "" || now.Before(s.next) || cfg.AgyChoice != AgyPrivate && cfg.AgyChoice != AgyUpdate {
		return
	}
	s.running, s.share, s.shown, s.err = cfg.AgyChoice, 0, 0, nil
	log.Printf("现有的 agy 太旧，按设置处理：%s", s.running)
	progress := func(share float64) {
		s.mu.Lock()
		s.share = share
		s.mu.Unlock()
	}
	go func(how string) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
		defer cancel()
		var err error
		if how == AgyPrivate {
			_, err = FetchAgy(ctx, progress)
		} else {
			err = agycli.Upgrade(ctx, agycli.Installed(ctx, cfg.Agy), io.Discard, progress)
		}
		s.mu.Lock()
		s.running, s.err = "", err
		if err != nil {
			s.next = now.Add(min(time.Hour<<s.failures, spareEvery))
			s.failures = min(s.failures+1, 5)
			log.Printf("获取新版 agy 失败：%v", err)
		} else {
			s.next, s.failures = now.Add(spareEvery), 0
			log.Print("新版 agy 已就绪")
		}
		s.mu.Unlock()
		s.done <- struct{}{}
	}(s.running)
}

// takeSpare asks again as soon as there is a newer agy, and shows how far the download is.
func (d *Daemon) takeSpare(now time.Time) {
	select {
	case <-d.spare.done:
		for _, h := range d.homes {
			if h.stale {
				h.asked = time.Time{}
			}
		}
		d.changed = true
	default:
	}
	d.spare.mu.Lock()
	defer d.spare.mu.Unlock()
	if p := int(d.spare.share * 20); d.spare.running != "" && p != d.spare.shown {
		d.spare.shown, d.changed = p, true
	}
	if d.spare.running == "" && !d.polling && now.Sub(d.spare.tidied) > time.Minute {
		d.spare.tidied = now
		if p := spareAgy(); p != "" && !d.needs(p) && os.RemoveAll(file("agy")) == nil {
			d.log.Print("本机的 agy 已经够新，删除了单独下载的那一份")
		}
	}
}

// needs reports whether the client's own copy answers for some home, or may have to.
func (d *Daemon) needs(spare string) bool {
	for _, h := range d.homes {
		h.mu.Lock()
		last := h.last
		h.mu.Unlock()
		if last == "" || last == spare {
			return true
		}
	}
	return false
}

// noteOf explains why the account of a home is unknown.
func (d *Daemon) noteOf(h *home) string {
	if h.note == "" || !h.stale {
		return h.note
	}
	d.spare.mu.Lock()
	defer d.spare.mu.Unlock()
	switch {
	case d.spare.running == AgyPrivate:
		return fmt.Sprintf("正在下载用于查询的 agy（%d%%）", int(d.spare.share*100))
	case d.spare.running == AgyUpdate:
		return "正在更新本机的 agy"
	case d.spare.err != nil:
		return h.note + "；获取新版失败：" + d.spare.err.Error()
	case d.cfg.AgyChoice == "" || d.cfg.AgyChoice == AgyLater:
		return h.note + "。请在设备上运行 agy-meter agy 选择处理方式"
	}
	return h.note
}
