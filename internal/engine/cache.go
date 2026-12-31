package engine

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/library"
	"rollcall/internal/phone"
	"rollcall/internal/win"
)

const scanCacheVersion = 1

type dbStamp struct {
	Size    int64 `json:"size"`
	Mod     int64 `json:"mod"`
	WalSize int64 `json:"walSize"`
	WalMod  int64 `json:"walMod"`
}

type cachedItem struct {
	Phone string `json:"p"`
	Size  int64  `json:"s"`
	Mod   int64  `json:"m"`
	Made  int64  `json:"c,omitempty"`
	Owner int    `json:"o"`
	Base  string `json:"b"`
}

type cachedPhoto struct {
	Dir          string `json:"d"`
	File         string `json:"f"`
	OriginalName string `json:"on,omitempty"`
	OriginalSize int64  `json:"os,omitempty"`
	Video        bool   `json:"v,omitempty"`
	Taken        int64  `json:"t,omitempty"`
	Hidden       bool   `json:"h,omitempty"`
	Burst        bool   `json:"b,omitempty"`
	Favorite     bool   `json:"fv,omitempty"`
	Zone         int    `json:"z,omitempty"`
	Zoned        bool   `json:"zd,omitempty"`
	Files        []int  `json:"fl,omitempty"`
	Missing      bool   `json:"ms,omitempty"`
	Small        bool   `json:"sm,omitempty"`
}

type scanCache struct {
	Version int           `json:"v"`
	SavedAt int64         `json:"at"`
	Stamp   dbStamp       `json:"stamp"`
	Known   bool          `json:"known"`
	Shared  int           `json:"shared"`
	Sent    int           `json:"sent"`
	Items   []cachedItem  `json:"items"`
	Photos  []cachedPhoto `json:"photos"`
}

func scanCachePath(root, udid string) string {
	id := sha256.Sum256([]byte(udid))
	return filepath.Join(root, notes, fmt.Sprintf("%x.scan.gz", id[:6]))
}

// phoneDBStamp reads the size and modification time of the phone's Photos.sqlite
// and its WAL file in two fast Stat RPCs (~20 ms).
func phoneDBStamp(ph *phone.Phone) (dbStamp, error) {
	c, err := ph.Dial()
	if err != nil {
		return dbStamp{}, err
	}
	defer c.Close()
	return connDBStamp(c)
}

func connDBStamp(c *afc.Conn) (dbStamp, error) {
	var st dbStamp
	info, err := c.Stat("/PhotoData/Photos.sqlite")
	if err != nil {
		if errors.Is(err, afc.ErrNotFound) {
			return st, nil
		}
		return st, err
	}
	st.Size, st.Mod = info.Size, info.Modified.UnixNano()
	if wal, err := c.Stat("/PhotoData/Photos.sqlite-wal"); err == nil {
		st.WalSize, st.WalMod = wal.Size, wal.Modified.UnixNano()
	} else if afc.IsConnError(err) {
		return st, err
	}
	return st, nil
}

func saveScanCache(root, udid string, p *plan) error {
	if root == "" || udid == "" || p == nil || !p.known {
		return nil
	}
	path := scanCachePath(root, udid)
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		win.Hide(dir)
	}
	sc := scanCache{
		Version: scanCacheVersion,
		SavedAt: time.Now().Unix(),
		Stamp:   p.stamp,
		Known:   p.known,
		Shared:  p.shared,
		Sent:    p.sent,
		Items:   make([]cachedItem, len(p.items)),
		Photos:  make([]cachedPhoto, len(p.photos)),
	}
	for i, it := range p.items {
		var mod, made int64
		if !it.mod.IsZero() {
			mod = it.mod.UnixNano()
		}
		if !it.made.IsZero() {
			made = it.made.UnixNano()
		}
		sc.Items[i] = cachedItem{
			Phone: it.phone,
			Size:  it.size,
			Mod:   mod,
			Made:  made,
			Owner: it.owner,
			Base:  it.base,
		}
	}
	for i, ph := range p.photos {
		var taken int64
		if !ph.Taken.IsZero() {
			taken = ph.Taken.UnixNano()
		}
		sc.Photos[i] = cachedPhoto{
			Dir:          ph.Dir,
			File:         ph.File,
			OriginalName: ph.OriginalName,
			OriginalSize: ph.OriginalSize,
			Video:        ph.Video,
			Taken:        taken,
			Hidden:       ph.Hidden,
			Burst:        ph.Burst,
			Favorite:     ph.Favorite,
			Zone:         ph.Zone,
			Zoned:        ph.Zoned,
			Files:        ph.files,
			Missing:      ph.missing,
			Small:        ph.small,
		}
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	err = json.NewEncoder(gz).Encode(&sc)
	if cerr := gz.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func loadScanCache(root, udid string) (*plan, time.Time, bool) {
	if root == "" || udid == "" {
		return nil, time.Time{}, false
	}
	f, err := os.Open(scanCachePath(root, udid))
	if err != nil {
		return nil, time.Time{}, false
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, time.Time{}, false
	}
	defer gz.Close()
	var sc scanCache
	if err := json.NewDecoder(gz).Decode(&sc); err != nil || sc.Version != scanCacheVersion || !sc.Known {
		return nil, time.Time{}, false
	}
	p := &plan{
		known:  sc.Known,
		shared: sc.Shared,
		sent:   sc.Sent,
		stamp:  sc.Stamp,
		items:  make([]item, len(sc.Items)),
		photos: make([]photo, len(sc.Photos)),
	}
	for i, ci := range sc.Items {
		if ci.Phone == "" || ci.Base == "" || ci.Owner < -1 || ci.Owner >= len(sc.Photos) {
			return nil, time.Time{}, false
		}
		var mod, made time.Time
		if ci.Mod != 0 {
			mod = time.Unix(0, ci.Mod)
		}
		if ci.Made != 0 {
			made = time.Unix(0, ci.Made)
		}
		p.items[i] = item{
			phone: ci.Phone,
			size:  ci.Size,
			mod:   mod,
			made:  made,
			owner: ci.Owner,
			base:  ci.Base,
			state: waiting,
		}
	}
	for i, cp := range sc.Photos {
		for _, fi := range cp.Files {
			if fi < 0 || fi >= len(sc.Items) {
				return nil, time.Time{}, false
			}
		}
		var taken time.Time
		if cp.Taken != 0 {
			taken = time.Unix(0, cp.Taken)
		}
		p.photos[i] = photo{
			Asset: library.Asset{
				Dir:          cp.Dir,
				File:         cp.File,
				OriginalName: cp.OriginalName,
				OriginalSize: cp.OriginalSize,
				Video:        cp.Video,
				Taken:        taken,
				Hidden:       cp.Hidden,
				Burst:        cp.Burst,
				Favorite:     cp.Favorite,
				Zone:         cp.Zone,
				Zoned:        cp.Zoned,
			},
			files:   cp.Files,
			missing: cp.Missing,
			small:   cp.Small,
		}
	}
	p.lay()
	return p, time.Unix(sc.SavedAt, 0), true
}
