package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agy-meter/internal/client"
)

// object is a JSON object that keeps the order and the text of its members, so that
// editing one key leaves the rest of the user's file as it was.
type object []member

type member struct {
	key string
	raw json.RawMessage
}

func parseObject(b []byte) (object, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("不是 JSON 对象")
	}
	var o object
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		m := member{key: k.(string)}
		if err := dec.Decode(&m.raw); err != nil {
			return nil, err
		}
		o = append(o, m)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return o, nil
}

func (o object) get(key string) json.RawMessage {
	for _, m := range o {
		if m.key == key {
			return m.raw
		}
	}
	return nil
}

// set replaces a member, appends it, or removes it when raw is nil.
func (o object) set(key string, raw json.RawMessage) object {
	var out object
	done := false
	for _, m := range o {
		if m.key == key {
			done = true
			if raw == nil {
				continue
			}
			m.raw = raw
		}
		out = append(out, m)
	}
	if !done && raw != nil {
		out = append(out, member{key, raw})
	}
	return out
}

func (o object) bytes() []byte {
	var b bytes.Buffer
	b.WriteString("{")
	for i, m := range o {
		if i > 0 {
			b.WriteString(",")
		}
		k, _ := json.Marshal(m.key)
		fmt.Fprintf(&b, "\n  %s: %s", k, m.raw)
	}
	b.WriteString("\n}\n")
	return b.Bytes()
}

// backup allows uninstalling to give back the exact file that was there before.
type backup struct {
	Existed  bool            `json:"existed"`
	Original []byte          `json:"original"`
	Written  string          `json:"written"` // hash of the file as we left it
	Command  string          `json:"command"` // our command line in it
	Previous json.RawMessage `json:"previous,omitempty"`
}

func settingsPath() string {
	return filepath.Join(home(), ".gemini", "antigravity-cli", "settings.json")
}

func backupPath() string { return filepath.Join(client.Home(), "settings-backup.json") }

func readBackup() (*backup, error) {
	b, err := os.ReadFile(backupPath())
	if err != nil {
		return nil, err
	}
	var bak backup
	return &bak, json.Unmarshal(b, &bak)
}

func (bak *backup) save() error {
	b, _ := json.Marshal(bak)
	return client.WriteFile(backupPath(), b, 0o600)
}

// isOurs recognises a status line of this program, however its path was written. Taking it
// for the user's own would make the status line call itself without end.
func isOurs(cmd string) bool {
	return strings.HasSuffix(cmd, " statusline") && strings.Contains(strings.ToLower(cmd), "agy-meter")
}

func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func fileMode(path string) os.FileMode {
	if st, err := os.Stat(path); err == nil {
		return st.Mode().Perm()
	}
	return 0o644
}

func setStatusLine(cfg *client.Config) error {
	path := settingsPath()
	orig, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	o, perr := parseObject(orig)
	if perr != nil {
		return fmt.Errorf("%s 不是合法的 JSON，没有改动它：%v", path, perr)
	}
	ours := command("statusline")
	prev := o.get("statusLine")
	var line map[string]any
	if prev != nil && json.Unmarshal(prev, &line) != nil {
		line = nil // the documentation warns about users writing true or false here
	}
	cmd, _ := line["command"].(string)
	bak, err := readBackup()
	// Installed earlier: keep the first backup. A file that nobody touched since we wrote it
	// holds our line, however it reads.
	if err == nil && cmd != "" && (cmd == ours || cmd == bak.Command || hash(orig) == bak.Written) {
		if cmd == ours && bak.Command == ours {
			return nil
		}
		line["command"] = ours
		raw, _ := json.Marshal(line)
		out := o.set("statusLine", raw).bytes()
		if hash(orig) == bak.Written {
			bak.Written = hash(out)
		}
		bak.Command = ours
		if err := bak.save(); err != nil {
			return err
		}
		return writeInPlace(path, out)
	}
	if isOurs(cmd) { // the backup is lost; what is left of the file is the best original there is
		o, prev, line, cmd = o.set("statusLine", nil), nil, nil, ""
		orig = o.bytes()
	}
	cfg.StatusLine = ""
	if cmd != "" && line["enabled"] != false {
		cfg.StatusLine = cmd // keep showing the user's own line, with its options
		line["command"] = ours
	} else {
		line = map[string]any{"type": "command", "command": ours, "stack_with_default": true}
	}
	raw, err := json.Marshal(line)
	if err != nil {
		return err
	}
	out := o.set("statusLine", raw).bytes()
	bak = &backup{Existed: orig != nil, Original: orig, Written: hash(out), Command: ours, Previous: prev}
	if err := bak.save(); err != nil {
		return err
	}
	if err := cfg.Save(); err != nil {
		return err
	}
	return writeInPlace(path, out)
}

func restoreStatusLine() error {
	bak, err := readBackup()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("找不到 settings.json 的备份")
	}
	path := settingsPath()
	cur, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if hash(cur) == bak.Written { // untouched since: give back the original bytes
		if !bak.Existed {
			return os.Remove(path)
		}
		return writeInPlace(path, bak.Original)
	}
	o, err := parseObject(cur)
	if err != nil {
		return fmt.Errorf("%s 不是合法的 JSON，请手动删除其中的 statusLine", path)
	}
	var line map[string]any
	json.Unmarshal(o.get("statusLine"), &line)
	if line["command"] != bak.Command {
		return nil // the user has set something else in the meantime
	}
	return writeInPlace(path, o.set("statusLine", bak.Previous).bytes())
}

// writeInPlace keeps the mode, and follows a symlink that a dotfiles manager may have set.
func writeInPlace(path string, b []byte) error {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	return client.WriteFile(path, b, fileMode(path))
}
