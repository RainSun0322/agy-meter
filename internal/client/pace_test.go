package client

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"agy-meter/internal/agydb/agydbtest"
	"agy-meter/internal/api"
)

// clockwork is a client with somebody signed in, whose agy counts how often it is asked for
// the quota.
type clockwork struct {
	*rig
	cfg   *Config
	dir   string
	calls int
	db    *agydbtest.DB
}

func newClockwork(t *testing.T, pace api.Pace) *clockwork {
	r := newRig(t)
	r.d.q.Close()
	usage, _ := filepath.Abs(filepath.Join("..", "agycli", "testdata", "usage_family.json"))
	c := &clockwork{rig: r, dir: t.TempDir()}
	t.Setenv("AGY_STANDIN", c.dir)
	t.Setenv("AGY_STANDIN_USAGE", usage)
	os.WriteFile(filepath.Join(c.dir, "own"), []byte("alice@gmail.com"), 0o600)
	cfg := *r.d.cfg
	cfg.Agy, _ = os.Executable()
	c.cfg = &cfg
	r.srv.pace = pace
	c.db = agydbtest.Create(t, filepath.Join(r.dir, "a.db"))
	t.Cleanup(func() { c.db.Close() })
	c.start(c.cfg)
	return c
}

func (c *clockwork) asked() int {
	b, _ := os.ReadFile(filepath.Join(c.dir, "asked"))
	return len(b)
}

// pass lets time go by, with one call of a model every minute if talking.
func (c *clockwork) pass(minutes int, talking bool) {
	for range minutes {
		if talking {
			c.calls++
			c.db.Turn(c.now, "m", "M", agydbtest.Usage{ID: strconv.Itoa(c.calls), Input: 1})
		}
		c.run(6) // enough for a question, a report and its answer
		c.now = c.now.Add(time.Minute - 6*tick)
	}
}

func (c *clockwork) restart() {
	c.d.q.Close()
	c.start(c.cfg)
}

func TestWhenTheQuotaIsAskedFor(t *testing.T) {
	const min = 60
	for name, x := range map[string]struct {
		pace                              api.Pace
		first, talk, after, night, reboot int
	}{
		// first: before anything was used. talk: 40 minutes of work. after: the hour that follows.
		// night: twelve idle hours. reboot: the client starts again, when the last reading is old.
		"off":                   {api.Pace{NoPoll: true}, 0, 0, 0, 0, 0},
		"off, every 10 minutes": {api.Pace{NoPoll: true, Every: 10 * min}, 0, 0, 0, 0, 0},
		"after use":             {api.Pace{}, 1, 3, 1, 0, 0},
		"after use, every 10":   {api.Pace{Every: 10 * min}, 1, 4, 1, 0, 0},
		"after use, every 30":   {api.Pace{Every: 30 * min}, 1, 2, 1, 0, 0},
		"timed":                 {api.Pace{Idle: 60 * min}, 1, 3, 1, 12, 0},
		"timed, every 4 hours":  {api.Pace{Idle: 240 * min}, 1, 3, 1, 3, 0},
		"rarely reported":       {api.Pace{Idle: 60 * min, Every: 240 * min}, 1, 0, 0, 3, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClockwork(t, x.pace)
			total := 0
			step := func(what string, want int, do func()) {
				t.Helper()
				do()
				n := c.asked() - total
				if total += n; n != want {
					t.Errorf("%s: asked %d times, want %d", what, n, want)
				}
			}
			step("first", x.first, func() { c.pass(1, false) })
			c.now = c.now.Add(4 * time.Hour) // asleep
			if x.pace.Idle > 0 {
				c.pass(2, false)
				total = c.asked()
				c.now = c.now.Add(20 * time.Minute)
			}
			step("while talking", x.talk, func() { c.pass(40, true) })
			step("after", x.after, func() { c.pass(59, false) })
			step("at night", x.night, func() { c.pass(12*60, false) })
			step("after a restart", x.reboot, func() { c.restart(); c.pass(1, false) })
			if n := len(c.srv.calls()); n != 40 && x.pace.Every < 240*min {
				t.Errorf("%d of 40 calls arrived", n)
			}
		})
	}
}

// With an interval, every report of usage comes with a reading that includes this usage.
func TestReadingsComeWithTheUsage(t *testing.T) {
	c := newClockwork(t, api.Pace{Every: 10 * 60})
	c.pass(1, false)
	c.now = c.now.Add(time.Hour)
	c.srv.reports = nil
	c.pass(35, true)
	c.pass(30, false)
	var last, times int64
	calls := 0
	for _, rep := range c.srv.reports {
		if len(rep.Usage) == 0 {
			if len(rep.Quota) > 0 {
				t.Error("a reading came alone")
			}
			continue
		}
		if calls += len(rep.Usage); len(rep.Quota) != 4 {
			t.Fatalf("%d calls came with %d gauges", len(rep.Usage), len(rep.Quota))
		}
		at := rep.Quota[0].At
		if newest := rep.Usage[len(rep.Usage)-1].TS; at < newest || at-last < 10*60 {
			t.Errorf("read %d s after the newest call and %d s after the last reading", at-newest, at-last)
		}
		last = at
		times++
	}
	if calls != 35 || times != 5 { // at once, then every ten minutes, and what was left
		t.Errorf("%d calls in %d reports", calls, times)
	}
}

// A question without an answer is asked again, but less and less often.
func TestAgyDoesNotAnswer(t *testing.T) {
	c := newClockwork(t, api.Pace{})
	broken := filepath.Join(c.dir, "broken")
	os.WriteFile(broken, nil, 0o600)
	c.pass(24*60, false)
	if n := c.asked(); n != 1 {
		t.Errorf("asked %d times about an account that was never used", n)
	}
	c.pass(1, true)
	c.pass(24*60, false)
	if n := c.asked(); n != 1+6 { // at once, then after 1/2, 1, 2, 4 and 8 hours more
		t.Errorf("asked %d times in the day after it was used", n-1)
	}
	os.Remove(broken)
	c.pass(24*60, false)
	c.pass(1, true)
	c.pass(24*60, false)
	if n := c.asked(); n != 1+6+1+1 {
		t.Errorf("asked %d times after it worked again", n-7)
	}
}

// Between reports the server learns that the device is still there, and the device what the
// server wishes by now.
func TestSignsOfLifeBetweenReports(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true, Every: 60 * 60})
	c.pass(2, true) // the first call goes out at once
	n := len(c.srv.reports)
	c.pass(30, true)
	quiet := c.srv.reports[n:]
	if len(quiet) < 4 || len(quiet) > 7 {
		t.Errorf("%d contacts in half an hour", len(quiet))
	}
	for _, rep := range quiet {
		if len(rep.Usage) != 0 || rep.Pending == 0 || len(rep.Accounts) != 1 {
			t.Errorf("%+v", rep)
		}
	}
	if s := ReadState(); s.Pending == 0 || s.Pace.Every != 60*60 {
		t.Errorf("%+v", s)
	}
	c.srv.pace.Every = 0
	c.pass(8, false)
	if got := len(c.srv.calls()); got != 32 {
		t.Errorf("%d of 32 calls after the interval was given up", got)
	}

	// What was waiting when the client ended goes out after it has started again.
	c.srv.pace.Every = 60 * 60
	c.pass(8, false)
	c.pass(5, true)
	c.restart()
	c.srv.reports = nil
	c.pass(2, false)
	if got := len(c.srv.calls()); got != 5 || len(c.srv.reports[0].Usage) != 0 {
		t.Errorf("%d calls, %d reports", got, len(c.srv.reports))
	}
	if c.asked() != 0 {
		t.Error("asked although that is switched off")
	}
}

// The only way to find out from an old agy whether anybody is signed in is to ask it for the
// quota. That must not happen either while it is not wanted.
func TestOldAgyIsNotAskedEither(t *testing.T) {
	c := newClockwork(t, api.Pace{NoPoll: true})
	os.Remove(filepath.Join(c.dir, "own"))
	c.pass(1, true)
	c.d.q.Close()
	old := filepath.Join(t.TempDir(), "old-agy")
	place(t, old)
	if runtime.GOOS == "windows" {
		old += ".exe"
	}
	c.cfg.Agy = old
	c.start(c.cfg)
	c.pass(3, true)
	if n, s := c.asked(), ReadState(); n != 0 || s.Problem == "" {
		t.Errorf("asked %d times, %+v", n, s)
	}
	c.srv.pace = api.Pace{}
	c.pass(8, false)
	if n, s := c.asked(), ReadState(); n != 1 || s.Problem != "" {
		t.Errorf("asked %d times after allowing it, %+v", n, s)
	}
}
