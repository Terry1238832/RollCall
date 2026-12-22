//go:build !windows

// Package win holds the few things that need Windows itself. This version is
// for development on other systems.
package win

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func Free(dir string) int64 {
	for {
		var s syscall.Statfs_t
		if syscall.Statfs(dir, &s) == nil {
			return int64(s.Bavail) * int64(s.Bsize)
		}
		up := filepath.Dir(dir)
		if up == dir {
			return -1
		}
		dir = up
	}
}

func KeepAwake() func()         { return func() {} }
func IsDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }
func Pictures() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Pictures")
}
func Open(target string)                      { exec.Command("xdg-open", target).Start() }
func OpenStore()                              { Open("https://apps.microsoft.com/detail/9NP83LWLPZ9K") }
func ChooseFolder(title, start string) string { return "" }
func Window(url string)                       { fmt.Println(url) }
func Alert(text string)                       { fmt.Fprintln(os.Stderr, text) }
func Hide(dir string)                         {}
func Only() bool                              { return true }
