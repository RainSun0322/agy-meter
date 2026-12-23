//go:build !windows && !darwin

package agycli

func systemProxy() string { return "" }
