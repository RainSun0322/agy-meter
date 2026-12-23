package setup

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"agy-meter/internal/client"
)

const label = "local.agy-meter"

func plistPath() string {
	return filepath.Join(home(), "Library", "LaunchAgents", label+".plist")
}

// domains lists where the agent can live: the desktop session, or the user's
// background session when logged in over SSH only.
func domains() []string {
	return []string{fmt.Sprintf("gui/%d", os.Getuid()), fmt.Sprintf("user/%d", os.Getuid())}
}

func installService(ctx context.Context) (string, error) {
	esc := func(s string) string { var b bytes.Buffer; xml.EscapeText(&b, []byte(s)); return b.String() }
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + label + `</string>
  <key>ProgramArguments</key><array><string>` + esc(Bin()) + `</string><string>run</string><string>--wait</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>StandardErrorPath</key><string>` + esc(filepath.Join(client.Home(), "stderr.log")) + `</string>
</dict></plist>
`
	if err := os.MkdirAll(filepath.Dir(plistPath()), 0o755); err != nil {
		return "", err
	}
	return "", os.WriteFile(plistPath(), []byte(plist), 0o644)
}

func startService(ctx context.Context) error {
	if _, err := os.Stat(plistPath()); err != nil {
		return err
	}
	var err error
	for _, d := range domains() {
		if run(ctx, "launchctl", "kickstart", d+"/"+label) == nil {
			return nil
		}
		if err = run(ctx, "launchctl", "bootstrap", d, plistPath()); err == nil {
			return nil
		}
	}
	return err
}

func stopService(ctx context.Context) {
	for _, d := range domains() {
		run(ctx, "launchctl", "bootout", d+"/"+label)
		// bootout returns before the job is gone, and a new bootstrap fails until then.
		for i := 0; i < 40 && run(ctx, "launchctl", "print", d+"/"+label) == nil; i++ {
			time.Sleep(250 * time.Millisecond)
		}
	}
}

func removeService(ctx context.Context) error {
	if err := os.Remove(plistPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
