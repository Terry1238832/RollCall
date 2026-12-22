package engine

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"rollcall/internal/win"
)

// record says that a file from the phone was copied and checked.
type record struct {
	Phone string `json:"phone"`
	Size  int64  `json:"size"`
	Mod   int64  `json:"mod"`
	Rel   string `json:"file"`
	SHA   string `json:"sha256"`
}

type manifest struct {
	mu      sync.Mutex
	path    string
	records map[string]record
}

const notes = ".rollcall"

func openManifest(root, udid string) *manifest {
	id := sha256.Sum256([]byte(udid))
	m := &manifest{path: filepath.Join(root, notes, fmt.Sprintf("%x.jsonl", id[:6])), records: map[string]record{}}
	f, err := os.Open(m.path)
	if err != nil {
		return m
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var r record
		// A line cut short by a crash is simply not believed.
		if json.Unmarshal(lines.Bytes(), &r) == nil && r.Phone != "" && r.SHA != "" && filepath.IsLocal(filepath.FromSlash(r.Rel)) {
			m.records[r.Phone] = r
		}
	}
	return m
}

func (m *manifest) add(r record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Dir(m.path)); err != nil {
		if err := os.MkdirAll(filepath.Dir(m.path), 0o755); err != nil {
			return err
		}
		win.Hide(filepath.Dir(m.path))
	}
	f, err := os.OpenFile(m.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	// The leading newline ends a line that a crash may have left unfinished.
	if _, err = f.Write(append(append([]byte{'\n'}, line...), '\n')); err == nil {
		m.records[r.Phone] = r
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
