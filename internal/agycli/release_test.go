package agycli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestRelease(t *testing.T) {
	program := bytes.Repeat([]byte("agy "), 50_000)
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	w := tar.NewWriter(z)
	for name, b := range map[string][]byte{"README": []byte("x"), "antigravity": program, "zz": program} {
		w.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(b)), Typeflag: tar.TypeReg})
		w.Write(b)
	}
	w.Close()
	z.Close()

	files, r := map[string][]byte{"/agy.exe": program, "/agy.tar.gz": packed.Bytes(), "/empty.tar.gz": nil}, Release{Version: "1.6.3"}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/manifests/"+runtime.GOOS+"_"+runtime.GOARCH+".json" {
			json.NewEncoder(w).Encode(r)
		} else if b, ok := files[q.URL.Path]; ok {
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Write(b)
		} else {
			http.NotFound(w, q)
		}
	}))
	defer s.Close()
	defer func(old string) { Releases = old }(Releases)
	Releases = s.URL

	ctx, c := context.Background(), s.Client()
	for name, b := range files {
		sum := sha512.Sum512(b)
		r.URL, r.SHA512 = s.URL+name, hex.EncodeToString(sum[:])
		got, err := Latest(ctx, c)
		if err != nil || got != r {
			t.Fatal(got, err)
		}
		dir, last := t.TempDir(), 0.0
		path := filepath.Join(dir, "new", "agy")
		err = got.Install(ctx, c, path, func(x float64) { last = x })
		if strings.HasPrefix(name, "/empty") {
			if err == nil {
				t.Error("an empty archive was accepted")
			}
			continue
		}
		if have, _ := os.ReadFile(path); err != nil || !bytes.Equal(have, program) || last != 1 {
			t.Errorf("%s: %v, %d bytes, progress %g", name, err, len(have), last)
		}
		if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o755 {
			t.Error(st.Mode())
		}
		got.SHA512 = strings.Repeat("0", 128)
		if err := got.Install(ctx, c, filepath.Join(dir, "bad", "agy"), nil); err == nil {
			t.Error("a wrong checksum was accepted")
		}
		if es, _ := os.ReadDir(filepath.Join(dir, "bad")); len(es) != 0 {
			t.Error("left behind:", es)
		}
	}
	r.URL = s.URL + "/missing"
	if err := r.Install(ctx, c, filepath.Join(t.TempDir(), "agy"), nil); err == nil || !strings.Contains(err.Error(), "404") {
		t.Error(err)
	}
	for _, bad := range []Release{{}, {Version: "../x", URL: r.URL, SHA512: r.SHA512}, {Version: "1.6.3", URL: r.URL, SHA512: "x"}} {
		r = bad
		if _, err := Latest(ctx, c); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestParseProxy(t *testing.T) {
	for in, want := range map[string]string{
		"":                             "",
		"127.0.0.1:7890":               "http://127.0.0.1:7890",
		"http=a:1;https=b:2;socks=c:3": "http://b:2",
		"socks=c:3;https=b:2":          "http://b:2",
		"socks=c:3":                    "socks5://c:3",
		"http=a:1":                     "",
		"https=https://p.example:8":    "https://p.example:8",
	} {
		u, err := parseProxy(in, "https")
		if got := ""; err == nil {
			if u != nil {
				got = u.String()
			}
			if got != want {
				t.Errorf("%q -> %q, want %q", in, got, want)
			}
		} else {
			t.Error(in, err)
		}
	}
	out := "<dictionary> {\n  ExceptionsList : <array> {\n    0 : *.local\n  }\n  HTTPEnable : 0\n  HTTPProxy : old\n  HTTPSEnable : 1\n  HTTPSPort : 7890\n  HTTPSProxy : 127.0.0.1\n  SOCKSEnable : 1\n  SOCKSPort : 7891\n  SOCKSProxy : 127.0.0.1\n}\n"
	if got := fromScutil(out); got != "https=127.0.0.1:7890;socks=127.0.0.1:7891" {
		t.Error(got)
	}
	if got := fromScutil("<dictionary> {\n}\n"); got != "" {
		t.Error(got)
	}
}

// The texts are those of agy 1.6.3.
func TestWhyNobodyIsSignedIn(t *testing.T) {
	for text, want := range map[string]string{
		"Error: not signed in; run 'agy login' to sign in":                                                "没有登录",
		"Error: not signed in (saved credentials are expired or revoked); run 'agy login' to sign in":     "没有登录（登录已过期或被撤销，请重新登录）",
		"Error: not signed in (incomplete enterprise onboarding); launch 'agy' to complete it":            "没有登录（企业版登录还没有完成）",
		"Error: not signed in (blocked for someone@example.com); run 'agy login' to sign in":              "没有登录（blocked for ***）",
		"Error: not signed in (unrecognized saved credential format); run 'agy.exe login' to sign in\r\n": "",
	} {
		m := notSignedIn.FindStringSubmatch(text)
		if m == nil {
			t.Fatal(text)
		}
		err := CLI{}.signedOut(context.Background(), m[1])
		if want == "" {
			if old := (TooOld{}); !errors.As(err, &old) || !old.Unreadable || errors.Is(err, ErrSignedOut) {
				t.Errorf("%q: %v", text, err)
			}
		} else if err.Error() != want || !errors.Is(err, ErrSignedOut) {
			t.Errorf("%q: %v", text, err)
		}
	}
}
