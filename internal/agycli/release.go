package agycli

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Release is a published version of the official agy.
type Release struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA512  string `json:"sha512"`
}

// Releases is where the installer and the updater of agy look, too. Tests replace it.
var Releases = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app"

var (
	releaseVersion = regexp.MustCompile(`^\d+(\.\d+){1,3}$`)
	releaseSum     = regexp.MustCompile(`^[0-9a-fA-F]{128}$`)
)

func fetch(ctx context.Context, c *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("%s: %s", req.URL.Host, res.Status)
	}
	return res, nil
}

// Latest asks for the current release for this system.
func Latest(ctx context.Context, c *http.Client) (r Release, err error) {
	res, err := fetch(ctx, c, Releases+"/manifests/"+runtime.GOOS+"_"+runtime.GOARCH+".json")
	if err != nil {
		return r, err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&r); err != nil {
		return r, fmt.Errorf("agy 的发布信息无法识别：%w", err)
	}
	secure := strings.HasPrefix(r.URL, "https://") || strings.HasPrefix(Releases, "http://")
	if !releaseVersion.MatchString(r.Version) || !releaseSum.MatchString(r.SHA512) || !secure {
		return r, errors.New("agy 的发布信息不完整")
	}
	return r, nil
}

// Install downloads the program to path. Nothing appears there unless the checksum is right.
func (r Release) Install(ctx context.Context, c *http.Client, path string, progress func(share float64)) error {
	res, err := fetch(ctx, c, r.URL)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	sum := sha512.New()
	body := io.TeeReader(&counted{r: res.Body, total: res.ContentLength, report: progress}, sum)
	program := body
	if strings.HasSuffix(r.URL, ".tar.gz") {
		program, err = member(body, "antigravity")
	}
	if err == nil {
		_, err = io.Copy(f, program)
	}
	if err == nil {
		_, err = io.Copy(io.Discard, body) // the checksum covers all of the archive
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && hex.EncodeToString(sum.Sum(nil)) != strings.ToLower(r.SHA512) {
		err = errors.New("agy 的安装包校验失败")
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o755)
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Place is where the installer of agy puts the command line version.
func Place() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "agy", "bin", "agy.exe")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin", "agy")
}

// Upgrade brings the command line version at path up to date with its own updater. If there
// is none, it does what the official installer does.
func Upgrade(ctx context.Context, path string, out io.Writer, progress func(share float64)) error {
	command := "update"
	if path == "" {
		c := Client()
		r, err := Latest(ctx, c)
		if err != nil {
			return err
		}
		if err := r.Install(ctx, c, Place(), progress); err != nil {
			return err
		}
		path, command = Place(), "install"
	}
	cmd := exec.CommandContext(ctx, path, command)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = os.TempDir(), out, out, 3*time.Second
	hide(cmd)
	err := cmd.Run()
	if command == "install" {
		return nil // only sets up the shell, which the official installer does not insist on either
	}
	return err
}

// member returns the content of one file in a compressed archive.
func member(r io.Reader, name string) (io.Reader, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	for t := tar.NewReader(z); ; {
		h, err := t.Next()
		if err != nil {
			return nil, fmt.Errorf("agy 的安装包里没有程序：%w", err)
		}
		if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == name {
			return t, nil
		}
	}
}

type counted struct {
	r           io.Reader
	done, total int64
	report      func(float64)
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.done += int64(n); c.total > 0 && c.report != nil {
		c.report(float64(c.done) / float64(c.total))
	}
	return n, err
}
