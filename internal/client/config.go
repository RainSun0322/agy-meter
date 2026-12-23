// Package client collects usage on one device and reports it.
package client

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Home is the single directory that holds the program, its settings and its state.
func Home() string {
	if d := os.Getenv("AGY_METER_HOME"); d != "" {
		return d
	}
	h, err := os.UserHomeDir()
	if err != nil {
		h = "."
	}
	return filepath.Join(h, ".agy-meter")
}

func file(name string) string { return filepath.Join(Home(), name) }

type Config struct {
	Server string   `json:"server"`
	Token  string   `json:"token"`
	Salt   []byte   `json:"salt"`
	Device string   `json:"device"`
	Owner  string   `json:"owner"`
	Agy    string   `json:"agy,omitempty"`     // path of agy when it is not found by itself
	Roots  []string `json:"roots,omitempty"`   // extra directories with conversation databases
	T3Home string   `json:"t3_home,omitempty"` // of T3 Code, when it is not ~/.t3
	// AgyChoice is what the user wants done when every agy on this machine is too old.
	AgyChoice string `json:"agy_choice,omitempty"`
	// StatusLine is the command the user had configured before; it keeps running.
	StatusLine string `json:"status_line,omitempty"`
}

var ErrNotEnrolled = errors.New("本设备还没有注册，请先运行部署命令")

func LoadConfig() (*Config, error) {
	b, err := os.ReadFile(file("config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotEnrolled
	}
	if err != nil {
		return nil, err
	}
	c := new(Config)
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) Save() error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(file("config.json"), append(b, '\n'), 0o600)
}

// WriteFile replaces a file in one step, so readers never see half of it.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (c *Config) hash(kind, s string) string {
	m := hmac.New(sha256.New, c.Salt)
	m.Write([]byte(kind + "|" + s))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// AccountKey lets the server recognise one account on several devices without
// learning its address. The salt differs per owner.
func (c *Config) AccountKey(email string) string {
	return c.hash("account", strings.ToLower(strings.TrimSpace(email)))
}

func (c *Config) callID(id string) string { return c.hash("call", id) }

// MaskEmail keeps just enough of an address for its owner to recognise it. A custom
// domain can identify a person as well as a name does, so it is shortened too.
func MaskEmail(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 {
		return "***"
	}
	local, domain := []rune(email[:at]), email[at+1:]
	masked := string(local[0]) + "***"
	if len(local) > 2 {
		masked += string(local[len(local)-1])
	}
	if domain != "gmail.com" && domain != "googlemail.com" {
		tld := ""
		if i := strings.LastIndexByte(domain, '.'); i > 0 {
			domain, tld = domain[:i], domain[i:]
		}
		domain = string([]rune(domain)[0]) + "***" + tld
	}
	return masked + "@" + domain
}
