package agycli

import (
	"os"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 23, 12, 17, 0, 0, time.UTC)

func TestParseUsageFamilyPlan(t *testing.T) {
	b, err := os.ReadFile("testdata/usage_family.json") // captured from a real family account
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ParseUsage(b, now)
	if err != nil || len(rs) != 4 {
		t.Fatal(rs, err)
	}
	got := map[string]float64{}
	for _, r := range rs {
		got[r.Bucket] = r.Remaining
		if r.ResetAt == 0 || r.At != now.Unix() {
			t.Errorf("%+v", r)
		}
	}
	if got["gemini-weekly"] != 0.5897426009178162 || got["3p-5h"] != 0.9228017330169678 {
		t.Error(got)
	}
	if rs[0].Window != "weekly" || rs[1].Window != "5h" || rs[2].Models != "Claude Opus 5.5, Claude Sonnet 5.5" {
		t.Errorf("%+v", rs)
	}
}

func TestFullGaugeHasNoReset(t *testing.T) {
	rs, err := ParseUsage([]byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"G","buckets":[
		{"id":"gemini-weekly","window":"weekly","remaining_fraction":1,"reset_time":"2026-12-30T11:49:44Z"},
		{"id":"off","remaining_fraction":0.5,"disabled":true},{"id":"unknown"}]}]}}}`), now)
	if err != nil || len(rs) != 1 || rs[0].ResetAt != 0 {
		t.Fatal(rs, err)
	}
	for _, bad := range []string{``, `Error: Please sign in`, `{"status":"ERROR","error":"x"}`, `{"status":"SUCCESS"}`} {
		if _, err := ParseUsage([]byte(bad), now); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestParseAccount(t *testing.T) {
	for out, want := range map[string]string{
		"Signed in as a.b+c@example.com (Google OAuth).\n": "a.b+c@example.com",
		"Signed in as x@corp.example.org.\n":               "x@corp.example.org",
		"Signed in as y@example.com\n":                     "y@example.com",
		"Welcome back\n":                                   "",
		"Signed in as a service account\n":                 "",
	} {
		got, err := parseAccount(out)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("%q -> %q, %v", out, got, err)
		}
	}
}

func TestParseStatus(t *testing.T) {
	s, err := ParseStatus([]byte(`{"email":"a@example.com","plan_tier":"Antigravity Starter Quota","version":"1.6.3","cwd":"/secret",
		"quota":{"gemini-weekly":{"remaining_fraction":0.41,"reset_time":"2026-12-28T07:50:32Z","reset_in_seconds":5}}}`), now)
	if err != nil || s.Email != "a@example.com" || len(s.Quota) != 1 || s.Quota[0].Remaining != 0.41 || s.Quota[0].ResetAt == 0 {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err := ParseStatus([]byte(`{"agent_state":"authenticating"}`), now); err != nil || s.Email != "" || s.Quota != nil {
		t.Fatalf("%+v %v", s, err)
	}
}
