//go:build e2e

// Package e2e checks the whole chain with the real programs: agy talks to a local
// model endpoint that reports known token counts, the client is installed with the
// deploy command, and the server has to end up with exactly those counts.
//
// Run it after ./build.sh, and again whenever agy was updated:
//
//	go test -tags e2e -v ./e2e
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// model answers like the Gemini API and remembers what it charged.
type model struct {
	sync.Mutex
	calls, input, cached, output int64
	breaks                       bool // off the next answer after it has begun
}

func (m *model) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "enerateContent") {
		io.WriteString(w, `{"models":[],"totalTokens":1}`)
		return
	}
	m.Lock()
	n := m.calls
	m.calls++
	prompt, cached, answer, thoughts := 20011+n*1000, 7013+n*10, 211+n, 307+n
	m.input += prompt - cached
	m.cached += cached
	m.output += answer + thoughts
	end, breaks := `"finishReason":"STOP",`, m.breaks
	if m.breaks = false; breaks {
		end = ""
	}
	m.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"answer %d"}]},%s"index":0}],"usageMetadata":{"promptTokenCount":%d,"cachedContentTokenCount":%d,"candidatesTokenCount":%d,"thoughtsTokenCount":%d,"totalTokenCount":%d},"modelVersion":"gemini-4-neon","responseId":"e2e-%d-%d"}`+"\r\n\r\n",
		n, end, prompt, cached, answer, thoughts, prompt+answer+thoughts, os.Getpid(), n)
	if breaks {
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func post(t *testing.T, c *http.Client, method, url, body string, out any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("%s %s: %s %s", method, url, res.Status, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
	}
}

// findAgy returns the installed agy, or skips the test.
func findAgy(t *testing.T) string {
	real, _ := os.UserHomeDir()
	agy, err := exec.LookPath("agy")
	if err != nil {
		agy = filepath.Join(real, ".local", "bin", "agy")
	}
	out, err := exec.Command(agy, "--version").Output()
	if err != nil {
		t.Skip("agy is not installed")
	}
	t.Logf("agy %s", bytes.TrimSpace(out))
	return agy
}

// startServer runs the built server and signs in as its administrator.
func startServer(t *testing.T) (base string, admin *http.Client) {
	addr := freePort(t)
	srv := exec.Command("../dist/agy-meter-server", "-listen", addr, "-data", t.TempDir())
	pipe, _ := srv.StderrPipe()
	if err := srv.Start(); err != nil {
		t.Fatal(err, " - run ./build.sh first")
	}
	t.Cleanup(func() { srv.Process.Signal(syscall.SIGTERM); srv.Wait() })
	links := make(chan string, 1)
	go func() {
		for sc := bufio.NewScanner(pipe); sc.Scan(); {
			if m := regexp.MustCompile(`#link=(\S+)`).FindStringSubmatch(sc.Text()); m != nil {
				links <- m[1]
			}
		}
	}()
	var link string
	select {
	case link = <-links:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not print a setup link")
	}
	base = "http://" + addr
	jar, _ := cookiejar.New(nil)
	admin = &http.Client{Jar: jar}
	post(t, admin, "POST", base+"/api/link", `{"token":"`+link+`","username":"boss","password":"correct horse"}`, nil)
	return base, admin
}

// programs returns the number of calls by the program they were made in.
func programs(t *testing.T, c *http.Client, base string) map[string]int64 {
	t.Helper()
	var u struct {
		Rows []struct {
			Name  string
			Calls int64
		}
	}
	post(t, c, "GET", base+"/api/usage?by=app&days=30", "", &u)
	out := map[string]int64{}
	for _, r := range u.Rows {
		out[r.Name] = r.Calls
	}
	return out
}

func TestRealAgy(t *testing.T) {
	agy := findAgy(t)
	base, admin := startServer(t)
	var user struct{ ID int64 }
	post(t, admin, "POST", base+"/api/admin/users", `{"username":"guest"}`, &user)
	var code struct{ Unix string }
	post(t, admin, "POST", fmt.Sprintf("%s/api/admin/users/%d/deploy", base, user.ID), "", &code)

	/* ---- the sub-user's machine ---- */
	home := filepath.Join(t.TempDir(), "home dir") // with a space, on purpose
	settings := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o755)
	os.MkdirAll(filepath.Join(home, "project"), 0o755)
	original := "{\n\t\"modelProvider\": \"gemini\",\n\t\"statusLine\": { \"type\": \"command\", \"command\": \"echo mine\" }\n}"
	os.WriteFile(settings, []byte(original), 0o600)
	m := &model{}
	api := httptest.NewServer(m)
	defer api.Close()
	env := []string{"HOME=" + home, "PATH=" + filepath.Dir(agy) + ":/usr/bin:/bin", "LANG=C.UTF-8", "TERM=xterm-256color", "AGY_CLI_DISABLE_AUTO_UPDATE=true",
		"GEMINI_API_KEY=not-a-real-key", "GOOGLE_GEMINI_BASE_URL=" + api.URL, "AGY_METER_UNIT_DIR=" + filepath.Join(home, "no-systemd")}
	sh := func(script string) string {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Env, c.Dir = env, filepath.Join(home, "project")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s\n%v\n%s", script, err, out)
		}
		return string(out)
	}
	ask := func(args string) {
		t.Helper()
		out := sh(fmt.Sprintf(`agy -p %s --output-format json </dev/null 2>/dev/null`, args))
		if !strings.Contains(out, `"SUCCESS"`) {
			t.Fatal(out)
		}
	}
	matches := func(what string) {
		t.Helper()
		var u struct {
			Total struct {
				Calls, Input, Output int64
				CacheRead            int64 `json:"cache_read"`
			}
		}
		deadline := time.Now().Add(40 * time.Second)
		for {
			post(t, admin, "GET", base+"/api/usage", "", &u)
			m.Lock()
			ok := u.Total.Calls == m.calls && u.Total.Input == m.input && u.Total.CacheRead == m.cached && u.Total.Output == m.output
			want := fmt.Sprint(m.calls, m.input, m.cached, m.output)
			m.Unlock()
			if ok {
				t.Logf("%s: server and model agree on %s", what, want)
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: server has %+v, the model charged %s", what, u.Total, want)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}

	ask("'before the installation'")
	out := sh(code.Unix)
	t.Log("\n" + out)
	if !strings.Contains(out, "首次上报成功") || !strings.Contains(out, "归属 guest") {
		t.Fatal("installation did not finish")
	}
	bin := "'" + filepath.Join(home, ".agy-meter", "bin", "agy-meter") + "' "
	t.Cleanup(func() {
		c := exec.Command("sh", "-c", "[ ! -e "+bin+" ] || "+bin+"uninstall")
		c.Env = env
		c.Run()
	})
	matches("history")
	ask("'one more'")
	ask("'and again' --continue")
	matches("live")
	m.Lock()
	m.breaks = true
	m.Unlock()
	ask("'the connection is lost once'") // agy tries again on its own, and both have cost something
	matches("after a broken answer")

	pid := func() int {
		b, _ := os.ReadFile(filepath.Join(home, ".agy-meter", "state.json"))
		var s struct{ PID int }
		json.Unmarshal(b, &s)
		return s.PID
	}
	old := pid()
	if err := syscall.Kill(old, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if s := sh(bin + "status"); !strings.Contains(s, "未运行") {
		t.Fatal(s)
	}
	ask("'agy brings it back'")
	matches("after a crash")
	if s := sh(bin + "status"); !strings.Contains(s, "运行中") || pid() == old {
		t.Fatal(s)
	}

	if s := sh(code.Unix); !strings.Contains(s, "只更新程序") { // the same command upgrades
		t.Fatal(s)
	}
	ask("'after the upgrade'")
	matches("after the upgrade")
	if got := programs(t, admin, base); len(got) != 1 || got["终端"] == 0 {
		t.Error("calls by program:", got)
	}

	last := pid()
	ask("'just before uninstalling'")
	t.Log(sh(bin + "uninstall"))
	matches("uninstalling sends the rest")
	if b, _ := os.ReadFile(settings); string(b) != original {
		t.Errorf("settings.json was not restored:\n%s", b)
	}
	for _, p := range []string{".agy-meter", ".gemini/config/plugins/agy-meter", "no-systemd/agy-meter.service"} {
		if _, err := os.Stat(filepath.Join(home, p)); err == nil {
			t.Error("left behind:", p)
		}
	}
	if syscall.Kill(last, 0) == nil {
		if b, _ := os.ReadFile("/proc/" + strconv.Itoa(last) + "/cmdline"); strings.Contains(string(b), "agy-meter") {
			t.Error("still running after uninstalling")
		}
	}
	ask("'agy still works'")

	if s := sh(code.Unix); !strings.Contains(s, "归属 guest") || strings.Contains(s, "-2」") { // back under its old name
		t.Fatal(s)
	}
	matches("installed again")
	sh(bin + "uninstall")
}
