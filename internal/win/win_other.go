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

// Disk returns the block size of the drive and the largest file it can hold (0: no limit).
func Disk(dir string) (block, largest int64) { return 1, 0 }

// Move renames a file and fails if the new name is taken.
func Move(from, to string) error {
	if err := os.Link(from, to); err == nil {
		return os.Remove(from)
	} else if os.IsExist(err) {
		return err
	}
	if _, err := os.Lstat(to); err == nil {
		return os.ErrExist
	}
	return os.Rename(from, to)
}

func KeepAwake() func()         { return func() {} }
func IsDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// InUse reports whether another program is holding on to a file.
func InUse(err error) bool { return false }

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
