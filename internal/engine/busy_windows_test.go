package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"rollcall/internal/win"
)

// hold keeps a file from being renamed for a while, as a virus scanner does.
func hold(name string, d time.Duration) {
	p, _ := syscall.UTF16PtrFromString(name)
	for i := 0; i < 5000; i++ {
		if h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0); err == nil {
			time.Sleep(d)
			syscall.CloseHandle(h)
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// While one photo waits for the virus scanner another one takes its name.
func TestNameTakenByAnotherPhotoMeanwhile(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.HEIC", 1_000_000, day(1))
	r.album("DCIM/101APPLE", "IMG_0001.HEIC", 8_000_000, day(1).Add(time.Minute))
	r.save()
	first := filepath.Join(r.root, "小林的 iPhone", "2026", "2026-05", "IMG_0001.HEIC")
	os.MkdirAll(filepath.Dir(first), 0o755)
	os.WriteFile(first, bytes.Repeat([]byte("x"), 1_000_000), 0o644)
	e := r.start()
	r.phone.BytesPerSec = 10_000_000
	go hold(first+".part", 2500*time.Millisecond)
	r.want(r.copied(e), 2, 2, 0, 0, 0, true)
	r.sameAsPhone(e)
	if n := len(r.files()); n != 3 {
		t.Fatalf("%d files", n)
	}
}

func TestNameTakenByTheUserMeanwhile(t *testing.T) {
	r := newRig(t)
	many(r, 1)
	e := r.start()
	target := filepath.Join(r.root, "小林的 iPhone", "2026", "2026-05", "IMG_0000.HEIC")
	go hold(target+".part", 1500*time.Millisecond)
	go func() {
		time.Sleep(800 * time.Millisecond)
		os.WriteFile(target, []byte("the user's own"), 0o644)
	}()
	r.want(r.copied(e), 1, 1, 0, 0, 0, true)
	r.sameAsPhone(e)
	if data, _ := os.ReadFile(target); string(data) != "the user's own" {
		t.Fatal("overwritten")
	}
}

func TestMoveNeverReplaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 150), strings.Repeat("b", 150)) // longer than the old limit of 260
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(a, []byte("a"), 0o644)
	os.WriteFile(b, []byte("b"), 0o644)
	if err := win.Move(a, b); !os.IsExist(err) {
		t.Fatalf("%v", err)
	}
	if data, _ := os.ReadFile(b); string(data) != "b" {
		t.Fatal("replaced")
	}
	os.Remove(b)
	if err := win.Move(a, b); err != nil {
		t.Fatal(err)
	}
}
