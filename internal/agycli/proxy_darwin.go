package agycli

import "os/exec"

func systemProxy() string {
	b, _ := exec.Command("/usr/sbin/scutil", "--proxy").Output()
	return fromScutil(string(b))
}
