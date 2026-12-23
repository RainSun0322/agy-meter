//go:build !linux && !windows

package client

func memAvailable() int { return -1 }
