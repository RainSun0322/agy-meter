package agycli

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

// system reads what the system settings hold: the variables of the machine and those of the
// user, which count more. Only the PATH is made up of both.
func system() (env []string) {
	path := ""
	for _, at := range []struct {
		root registry.Key
		key  string
	}{{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`}, {registry.CURRENT_USER, `Environment`}} {
		k, err := registry.OpenKey(at.root, at.key, registry.QUERY_VALUE)
		if err != nil {
			return nil
		}
		defer k.Close()
		names, err := k.ReadValueNames(0)
		if err != nil {
			return nil
		}
		for _, name := range names {
			v, kind, err := k.GetStringValue(name)
			if err != nil {
				continue // not a text
			}
			if x, err := registry.ExpandString(v); kind == registry.EXPAND_SZ && err == nil {
				v = x
			}
			if strings.EqualFold(name, "PATH") {
				path = strings.Trim(path+";"+v, ";")
			} else {
				env = append(env, name+"="+v)
			}
		}
	}
	return append(env, "PATH="+path)
}
