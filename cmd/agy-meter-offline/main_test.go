//go:build offline

package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Where this program is used, nothing may be uploaded. So the code that could do it must not even be
// in there. The ordinary client shows that the names are right.
func TestCannotUpload(t *testing.T) {
	upload := []string{"net/http.(*Client).", "net/http.(*Transport).", "crypto/tls.(*Conn).", "agy-meter/internal/client.post", "agy-meter/internal/client.sendAll"}
	for name, want := range map[string]bool{"agy-meter": true, "agy-meter-offline": false} {
		bin := filepath.Join(t.TempDir(), name)
		if out, err := exec.Command("go", "build", "-tags", "offline", "-o", bin, "../"+name).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		out, err := exec.Command("go", "tool", "nm", bin).Output()
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range upload {
			if strings.Contains(string(out), " "+x) != want {
				t.Errorf("%s: %s is there: %t", name, x, !want)
			}
		}
	}
}

func TestArguments(t *testing.T) {
	for args, want := range map[string]string{"extra": "无法识别的参数", "--days 7 --from 2026-12-01": "--days", "--days -1": "--days", "--to 2026-12-01": "--to 需要", "--from yesterday": "格式", "--from 2026-12-07 --to 2026-12-01": "早于"} {
		if err := run(t.Context(), strings.Fields(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}
