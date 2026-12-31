// Package win holds the few things that need Windows itself.
package win

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	mutex    = kernel32.NewProc("CreateMutexW")
	freeDisk = kernel32.NewProc("GetDiskFreeSpaceExW")
	cluster  = kernel32.NewProc("GetDiskFreeSpaceW")
	volume   = kernel32.NewProc("GetVolumePathNameW")
	about    = kernel32.NewProc("GetVolumeInformationW")
	awake    = kernel32.NewProc("SetThreadExecutionState")
	known    = shell32.NewProc("SHGetKnownFolderPath")
	execute  = shell32.NewProc("ShellExecuteW")
	message  = user32.NewProc("MessageBoxW")
	taskFree = ole32.NewProc("CoTaskMemFree")
)

// existing returns the folder dir is or will be in, or nil when there is no such drive.
func existing(dir string) *uint16 {
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			return nil
		}
		dir = up
	}
	name, _ := syscall.UTF16PtrFromString(dir)
	return name
}

// Disk describes the drive dir is or will be on: the size of the blocks it
// hands out, and the largest file it can hold (0 for no limit worth knowing).
func Disk(dir string) (block, largest int64) {
	name := existing(dir)
	if name == nil {
		return 1, 0
	}
	root := make([]uint16, 32768)
	if ok, _, _ := volume.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&root[0])), uintptr(len(root))); ok == 0 {
		return 1, 0
	}
	var sectors, bytes, free, all uint32
	block = 1
	if ok, _, _ := cluster.Call(uintptr(unsafe.Pointer(&root[0])), uintptr(unsafe.Pointer(&sectors)), uintptr(unsafe.Pointer(&bytes)), uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&all))); ok != 0 {
		block = max(int64(sectors)*int64(bytes), 1)
	}
	var system [64]uint16
	if ok, _, _ := about.Call(uintptr(unsafe.Pointer(&root[0])), 0, 0, 0, 0, 0, uintptr(unsafe.Pointer(&system[0])), uintptr(len(system))); ok != 0 {
		if kind := strings.ToUpper(syscall.UTF16ToString(system[:])); kind == "FAT" || kind == "FAT32" {
			largest = 1<<32 - 1
		}
	}
	return block, largest
}

// Move renames a file and fails if the new name is taken. os.Rename would
// replace the file that has it.
func Move(from, to string) error {
	a, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := syscall.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return syscall.MoveFile(a, b)
}

// Free returns the free bytes where dir is or will be, or -1.
func Free(dir string) int64 {
	name := existing(dir)
	if name == nil {
		return -1
	}
	var free uint64
	if ok, _, _ := freeDisk.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&free)), 0, 0); ok == 0 {
		return -1
	}
	return int64(free)
}

// KeepAwake stops the computer from going to sleep until the returned function is called.
func KeepAwake() func() {
	quit := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		const continuous, system = 0x80000000, 0x1
		awake.Call(continuous | system)
		<-quit
		awake.Call(continuous)
	}()
	return func() { close(quit) }
}

func IsDiskFull(err error) bool {
	// disk full, handle disk full, quota used up
	return errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39)) || errors.Is(err, syscall.Errno(1295))
}

// InUse reports whether another program is holding on to a file. That often
// passes by itself: a virus scanner looks at every new file for a moment.
func InUse(err error) bool {
	// access denied, sharing violation, lock violation, open in a mapping
	for _, code := range []syscall.Errno{5, 32, 33, 1224} {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}

// Pictures returns the user's Pictures folder, or a plain folder next to it when
// OneDrive has taken Pictures over: a phone's worth of photos would fill it up.
func Pictures() string {
	dir := pictures()
	if home, err := os.UserHomeDir(); err == nil && strings.Contains(strings.ToLower(dir), "onedrive") {
		return filepath.Join(home, "iPhone Photos")
	}
	return dir
}

func pictures() string {
	id := syscall.GUID{Data1: 0x33E28130, Data2: 0x4E1E, Data3: 0x4676, Data4: [8]byte{0x83, 0x5A, 0x98, 0x39, 0x5C, 0x3B, 0xC3, 0xBB}}
	var p *uint16
	if r, _, _ := known.Call(uintptr(unsafe.Pointer(&id)), 0, 0, uintptr(unsafe.Pointer(&p))); r == 0 && p != nil {
		defer taskFree.Call(uintptr(unsafe.Pointer(p)))
		return syscall.UTF16ToString(unsafe.Slice(p, length(p)))
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Pictures")
}

func length(p *uint16) int {
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return n
}

// Open shows a file, folder or link the way a double-click would.
func Open(target string) {
	verb, _ := syscall.UTF16PtrFromString("open")
	name, err := syscall.UTF16PtrFromString(target)
	if err == nil {
		execute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(name)), 0, 0, 1)
	}
}

func OpenStore() { Open("ms-windows-store://pdp/?ProductId=9NP83LWLPZ9K") } // Apple Devices

func hidden(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c
}

// ChooseFolder shows the Windows folder dialog. It returns "" when cancelled.
func ChooseFolder(title, start string) string {
	c := hidden(filepath.Join(os.Getenv("SystemRoot"), `System32\WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-STA", "-Command", `
[Console]::OutputEncoding = [Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
[Windows.Forms.Application]::EnableVisualStyles()
$owner = New-Object Windows.Forms.Form -Property @{ TopMost = $true; ShowInTaskbar = $false; Opacity = 0; StartPosition = 'CenterScreen' }
$owner.Show(); $owner.Activate()
$d = New-Object Windows.Forms.FolderBrowserDialog -Property @{ Description = $env:ROLLCALL_TITLE; SelectedPath = $env:ROLLCALL_START; ShowNewFolderButton = $true }
if ($d.ShowDialog($owner) -eq 'OK') { [Console]::Write($d.SelectedPath) }
$owner.Close()`)
	c.Env = append(os.Environ(), "ROLLCALL_TITLE="+title, "ROLLCALL_START="+start)
	out, err := c.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(string(out), "\ufeff"))
}

// Window opens the app's page in its own Edge window, or in the default browser.
func Window(url string) {
	for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		edge := filepath.Join(root, `Microsoft\Edge\Application\msedge.exe`)
		if _, err := os.Stat(edge); root == "" || err != nil {
			continue
		}
		if exec.Command(edge, "--app="+url, "--window-size=980,760").Start() == nil {
			return
		}
	}
	Open(url)
}

func Alert(text string) {
	body, _ := syscall.UTF16PtrFromString(text)
	title, _ := syscall.UTF16PtrFromString("RollCall")
	message.Call(0, uintptr(unsafe.Pointer(body)), uintptr(unsafe.Pointer(title)), 0x10)
}

// Hide keeps the app's own notes out of the way in Explorer.
func Hide(dir string) {
	if name, err := syscall.UTF16PtrFromString(dir); err == nil {
		syscall.SetFileAttributes(name, syscall.FILE_ATTRIBUTE_HIDDEN)
	}
}

// Only reports whether this is the only copy of the app this user has running.
func Only() bool {
	name, _ := syscall.UTF16PtrFromString(`Local\RollCall`)
	_, _, err := mutex.Call(0, 0, uintptr(unsafe.Pointer(name)))
	return err != syscall.Errno(183) // ERROR_ALREADY_EXISTS
}
