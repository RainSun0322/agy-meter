package agycli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// The real settings of the user are read, and put back.
func TestSystemSettings(t *testing.T) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	old, _, err := k.GetStringValue("Path")
	defer func() {
		if err != nil {
			k.DeleteValue("Path")
		} else {
			k.SetExpandStringValue("Path", old)
		}
		k.DeleteValue("AGY_TEST_PROXY")
		before = nil
	}()
	home := t.TempDir()
	t.Setenv("AGY_TEST_HOME", home)
	t.Setenv("PATH", `C:\only\here`)
	RefreshEnv()
	if p := strings.ToLower(os.Getenv("PATH")); !strings.Contains(p, `\system32`) || !strings.HasSuffix(p, `c:\only\here`) {
		t.Errorf("%q", p)
	}
	exe := filepath.Join(home, "agy", "agy.exe")
	os.MkdirAll(filepath.Dir(exe), 0o755)
	os.WriteFile(exe, nil, 0o755)
	if err := k.SetExpandStringValue("Path", strings.Trim(old+`;%AGY_TEST_HOME%\agy`, ";")); err != nil {
		t.Fatal(err)
	}
	k.SetStringValue("AGY_TEST_PROXY", "http://127.0.0.1:1")
	RefreshEnv()
	if all := All(""); len(all) == 0 || all[len(all)-1] != exe && all[0] != exe {
		t.Errorf("%q in %q", all, os.Getenv("PATH"))
	}
	if v := os.Getenv("AGY_TEST_PROXY"); v != "http://127.0.0.1:1" || os.Getenv("USERNAME") == "SYSTEM" {
		t.Errorf("%q, user %q", v, os.Getenv("USERNAME"))
	}
	k.DeleteValue("AGY_TEST_PROXY")
	if RefreshEnv(); os.Getenv("AGY_TEST_PROXY") != "" {
		t.Error("a variable that was removed is still there")
	}
}
