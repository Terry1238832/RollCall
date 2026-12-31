package engine

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/library"
	"rollcall/internal/phone"
)

type mark byte

const (
	waiting mark = '.'
	arrived mark = '#'
	failed  mark = 'x'
	cloud   mark = 'o' // the album lists it, the phone does not have it
	reduced mark = 'r' // the phone only has a smaller copy
)

// item is one file on the phone.
type item struct {
	phone string // e.g. DCIM/100APPLE/IMG_0001.HEIC
	size  int64
	mod   time.Time
	made  time.Time
	owner int // index into plan.photos, or -1 for files the album does not list
	base  string
	rel   string
	state mark
	why   string
	hash  string
}

// photo is one entry of the phone's album: a photo or a video.
type photo struct {
	library.Asset
	files   []int // everything that belongs to it: the original, live clip, edit
	missing bool
	small   bool
}

type plan struct {
	items  []item
	photos []photo // newest first
	known  bool    // the album database could be read
	shared int
	sent   int
	stamp  dbStamp // Photos.sqlite size/mod when scanned
	cached bool    // loaded from saved scan cache
	stale  bool    // cached scan whose phone Photos.sqlite changed since saving

	id      int64
	perCell int
	groups  []group // the squares of the wall
	groupOf []int   // photo index -> wall square index
}

func stem(name string) string { return strings.TrimSuffix(name, path.Ext(name)) }

func (p *plan) mark(ph *photo) mark {
	if ph.missing {
		return cloud
	}
	m := arrived
	for _, i := range ph.files {
		switch p.items[i].state {
		case failed:
			return failed
		case waiting:
			m = waiting
		}
	}
	if m == arrived && ph.small {
		return reduced
	}
	return m
}

const scanners = 4

// each runs work for every index on several connections at once.
func each(ph *phone.Phone, n int, work func(c *afc.Conn, i int) error) error {
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	next := make(chan int)
	quit := make(chan struct{})
	stop := func(err error) { once.Do(func() { first = err; close(quit) }) }
	for w := 0; w < min(scanners, n); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := ph.Dial()
			if err != nil {
				stop(err)
				return
			}
			defer c.Close()
			for i := range next {
				if err := work(c, i); err != nil {
					stop(err)
					return
				}
			}
		}()
	}
feed:
	for i := 0; i < n; i++ {
		select {
		case next <- i:
		case <-quit:
			break feed
		}
	}
	close(next)
	wg.Wait()
	return first
}

type scanProgress struct {
	stage string
	done  int
	total int
	found int
	bytes int64
}

func fetch(c *afc.Conn, from, to string, onBytes func(int64)) error {
	in, err := c.Open(from)
	if err != nil {
		return err
	}
	inClosed := false
	defer func() {
		if !inClosed && !c.Broken() {
			in.Close()
		}
	}()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	defer out.Close()
	for {
		data, err := in.Next()
		if len(data) > 0 {
			if _, err := out.Write(data); err != nil {
				return err
			}
			if onBytes != nil {
				onBytes(int64(len(data)))
			}
			continue
		}
		inClosed = true
		if closeErr := in.Close(); afc.IsConnError(closeErr) {
			return closeErr
		}
		if err != nil && err != io.EOF {
			return err
		}
		return out.Close()
	}
}

// readLibrary copies the phone's album database to a temporary folder and reads
// it there. The phone may be writing to it, so a torn copy is tried again.
func readLibrary(c *afc.Conn, onBytes func(int64)) (*library.Library, error) {
	var last error
	for try := 0; try < 3; try++ {
		dir, err := os.MkdirTemp("", "rollcall")
		if err != nil {
			return nil, err
		}
		var got int64
		if onBytes != nil {
			onBytes(0)
		}
		last = func() error {
			for _, end := range []string{"", "-wal", "-shm"} {
				err := fetch(c, "/PhotoData/Photos.sqlite"+end, filepath.Join(dir, "Photos.sqlite"+end), func(n int64) {
					got += n
					if onBytes != nil {
						onBytes(got)
					}
				})
				if err != nil && !(end != "" && errors.Is(err, afc.ErrNotFound)) {
					return err
				}
			}
			return nil
		}()
		var lib *library.Library
		if last == nil {
			lib, last = library.Read(filepath.Join(dir, "Photos.sqlite"))
		}
		os.RemoveAll(dir)
		if last == nil {
			return lib, nil
		}
		if c.Broken() || errors.Is(last, library.ErrUnknownSchema) || errors.Is(last, afc.ErrNotFound) {
			return nil, last
		}
	}
	return nil, last
}

// scan lists everything that has to end up on the computer. When knownManifest
// is non-nil, files already copied at original size skip redundant USB Stat RPCs.
func scan(ph *phone.Phone, knownManifest *manifest, progress func(scanProgress)) (*plan, error) {
	report := func(sp scanProgress) {
		if progress != nil {
			progress(sp)
		}
	}
	c, err := ph.Dial()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	p := &plan{known: true}
	if st, err := connDBStamp(c); err == nil {
		p.stamp = st
	} else if afc.IsConnError(err) {
		return nil, err
	}
	report(scanProgress{stage: "library"})
	lib, err := readLibrary(c, func(n int64) {
		report(scanProgress{stage: "library", bytes: n})
	})
	if err != nil {
		if c.Broken() {
			return nil, err
		}
		log.Print("album list: ", err)
		lib, p.known = &library.Library{}, false
	}
	p.shared, p.sent = lib.Shared, lib.Sent

	// Folders: the camera folders, plus wherever else the album says it keeps
	// originals. Photos that came down from iCloud are not in DCIM.
	report(scanProgress{stage: "folders"})
	folders := []string{}
	seen := map[string]bool{}
	add := func(d string) {
		if d != "" && !seen[strings.ToUpper(d)] {
			seen[strings.ToUpper(d)] = true
			folders = append(folders, d)
		}
	}
	names, err := c.List("/DCIM")
	if err != nil && !errors.Is(err, afc.ErrNotFound) {
		return nil, err
	}
	for idx, n := range names {
		if strings.HasPrefix(n, ".") {
			continue
		}
		info, err := c.Stat("/DCIM/" + n)
		if afc.IsConnError(err) {
			return nil, err
		}
		if err == nil && info.Dir {
			add("DCIM/" + n)
		}
		report(scanProgress{stage: "folders", done: idx + 1, total: len(names)})
	}
	for _, a := range lib.Assets {
		add(a.Dir)
	}

	var mu sync.Mutex
	found := []item{}
	listedFolders := 0
	report(scanProgress{stage: "files", done: 0, total: len(folders)})
	err = each(ph, len(folders), func(c *afc.Conn, i int) error {
		names, err := c.List("/" + folders[i])
		if err != nil {
			if afc.IsConnError(err) {
				return err
			}
		}
		mu.Lock()
		for _, n := range names {
			if !strings.HasPrefix(n, ".") {
				found = append(found, item{phone: folders[i] + "/" + n, owner: -1, state: waiting})
			}
		}
		listedFolders++
		done, count := listedFolders, len(found)
		mu.Unlock()
		report(scanProgress{stage: "files", done: done, total: len(folders), found: count})
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Edited versions live in a parallel tree, one folder per edited photo.
	type edit struct{ folder, name string }
	edits := []edit{}
	mutDone := 0
	err = each(ph, len(folders), func(c *afc.Conn, i int) error {
		names, err := c.List("/PhotoData/Mutations/" + folders[i])
		if err != nil {
			if afc.IsConnError(err) {
				return err
			}
		}
		mu.Lock()
		for _, n := range names {
			edits = append(edits, edit{folders[i], n})
		}
		mutDone++
		done, count := mutDone, len(found)
		mu.Unlock()
		report(scanProgress{stage: "edits", done: done, total: len(folders), found: count})
		return nil
	})
	if err != nil {
		return nil, err
	}
	rendered := map[string]string{} // edited file on the phone -> the photo it belongs to
	editDone := 0
	if len(edits) > 0 {
		report(scanProgress{stage: "edits", done: 0, total: len(edits), found: len(found)})
	}
	err = each(ph, len(edits), func(c *afc.Conn, i int) error {
		folder := "PhotoData/Mutations/" + edits[i].folder + "/" + edits[i].name + "/Adjustments"
		names, err := c.List("/" + folder)
		if err != nil {
			if afc.IsConnError(err) {
				return err
			}
		}
		mu.Lock()
		for _, n := range names {
			if strings.EqualFold(stem(n), "FullSizeRender") {
				file := folder + "/" + n
				rendered[file] = strings.ToUpper(edits[i].folder + "/" + edits[i].name)
				found = append(found, item{phone: file, owner: -1, state: waiting})
			}
		}
		editDone++
		done, count := editDone, len(found)
		mu.Unlock()
		if done%20 == 0 || done == len(edits) {
			report(scanProgress{stage: "edits", done: done, total: len(edits), found: count})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	keep := make([]bool, len(found))
	origSize := map[string]int64{}
	if knownManifest != nil && p.known {
		for _, a := range lib.Assets {
			origSize[strings.ToUpper(a.Path())] = a.OriginalSize
		}
	}
	var toStat []int
	done := 0
	for i := range found {
		if knownManifest != nil && p.known {
			upper := strings.ToUpper(found[i].phone)
			// Never skip Stat for edit sidecars/renders because re-edits overwrite them in place.
			editable := strings.HasPrefix(upper, "PHOTODATA/MUTATIONS/") || strings.ToUpper(path.Ext(upper)) == ".AAE"
			if !editable {
				if r, ok := knownManifest.records[found[i].phone]; ok && r.Size >= 0 && r.Mod > 0 {
					want, listed := origSize[upper]
					if (!listed || (want > 0 && r.Size >= want)) && (listed || strings.HasPrefix(upper, "DCIM/") || strings.HasPrefix(upper, "PHOTODATA/CPLASSETS/")) {
						keep[i] = true
						found[i].size = r.Size
						found[i].mod = time.Unix(0, r.Mod)
						found[i].made = found[i].mod
						done++
						continue
					}
				}
			}
		}
		toStat = append(toStat, i)
	}
	report(scanProgress{stage: "stat", done: done, total: len(found), found: len(found)})
	err = each(ph, len(toStat), func(c *afc.Conn, idx int) error {
		i := toStat[idx]
		info, err := c.Stat("/" + found[i].phone)
		if afc.IsConnError(err) {
			return err
		}
		mu.Lock()
		if err == nil && !info.Dir {
			keep[i], found[i].size, found[i].mod, found[i].made = true, info.Size, info.Modified, info.Created
		} else if err != nil && !errors.Is(err, afc.ErrNotFound) {
			// The phone lists it but will not describe it. Keep it, so it shows up as a failure.
			keep[i], found[i].size = true, -1
		}
		done++
		n := done
		mu.Unlock()
		if n%25 == 0 || n == len(found) {
			report(scanProgress{stage: "stat", done: n, total: len(found), found: n})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range found {
		if keep[i] {
			p.items = append(p.items, found[i])
		}
	}
	sort.Slice(p.items, func(a, b int) bool { return p.items[a].phone < p.items[b].phone })

	p.match(lib, rendered)
	p.lay()
	return p, nil
}

// match connects files with album entries.
func (p *plan) match(lib *library.Library, rendered map[string]string) {
	if p.known {
		for _, a := range lib.Assets {
			p.photos = append(p.photos, photo{Asset: a, missing: true})
		}
	} else {
		for _, it := range p.items {
			if ext := strings.ToUpper(path.Ext(it.phone)); rendered[it.phone] == "" && ext != ".AAE" {
				p.photos = append(p.photos, photo{Asset: library.Asset{Dir: path.Dir(it.phone), File: path.Base(it.phone), Taken: it.when()}, missing: true})
			}
		}
	}
	sort.SliceStable(p.photos, func(a, b int) bool { return p.photos[a].Taken.After(p.photos[b].Taken) })
	byPath, byStem := map[string]int{}, map[string]int{}
	for i, ph := range p.photos {
		key := strings.ToUpper(ph.Path())
		byPath[key] = i
		if _, taken := byStem[stem(key)]; !taken {
			byStem[stem(key)] = i
		}
	}
	trashedStem := map[string]bool{}
	for key := range lib.Trashed {
		trashedStem[stem(key)] = true
	}
	items := p.items[:0]
	for _, it := range p.items {
		key := strings.ToUpper(it.phone)
		group := stem(key)
		if r := rendered[it.phone]; r != "" {
			group = r
		}
		i, isOriginal := byPath[key]
		if !isOriginal {
			if lib.Trashed[key] || (trashedStem[group] && !has(byStem, group)) {
				continue // in Recently Deleted
			}
			if owner, ok := byStem[group]; ok {
				i = owner
			} else {
				i = -1
			}
		}
		it.owner = i
		name := path.Base(it.phone)
		if i >= 0 {
			ph := &p.photos[i]
			own := ph.File
			if ph.OriginalName != "" && !strings.HasPrefix(strings.ToUpper(ph.Dir), "DCIM/") {
				own = stem(ph.OriginalName) + path.Ext(ph.File)
			}
			name = stem(own) + path.Ext(it.phone)
			if rendered[it.phone] != "" {
				name = stem(own) + "_edited" + path.Ext(it.phone)
			}
			ph.files = append(ph.files, len(items))
			if isOriginal {
				ph.missing = false
				ph.small = it.size >= 0 && it.size < ph.OriginalSize
			}
		}
		it.base = clean(name)
		items = append(items, it)
	}
	p.items = items
}

func has(m map[string]int, k string) bool { _, ok := m[k]; return ok }

func (it *item) when() time.Time {
	if it.made.Unix() > 0 {
		return it.made
	}
	return it.mod
}

func (p *plan) taken(it *item) time.Time {
	if it.owner >= 0 && !p.photos[it.owner].Taken.IsZero() {
		return p.photos[it.owner].Taken
	}
	return it.when()
}

// clean makes a phone file name safe for Windows.
func clean(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimRight(name, " .")
	switch strings.ToUpper(stem(name)) {
	case "", "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3":
		name = "_" + name
	}
	return name
}

// place gives every file its spot under root. Files that belong together get
// the same name, and nothing that is already there is ever overwritten.
func (p *plan) place(root string, m *manifest, report func(done, total int)) {
	used := map[string]string{} // lower-case relative path -> phone path
	for phonePath, r := range m.records {
		used[strings.ToLower(r.Rel)] = phonePath
	}
	groups := map[string][]int{}
	order := []string{}
	total, placed := len(p.items), 0
	if report != nil {
		report(0, total)
	}
	for i := range p.items {
		it := &p.items[i]
		it.state, it.why, it.rel, it.hash = waiting, "", "", ""
		if it.size < 0 {
			it.state, it.why = failed, "stat"
		}
		if r, ok := m.records[it.phone]; ok && r.Size == it.size && r.Mod == it.mod.UnixNano() {
			it.rel = r.Rel
			if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(r.Rel))); err == nil && info.Size() == it.size {
				it.state, it.hash = arrived, r.SHA
			}
			placed++
			if report != nil && (placed%100 == 0 || placed == total) {
				report(placed, total)
			}
			continue
		}
		key := it.phone
		if it.owner >= 0 {
			key = fmt.Sprint("#", it.owner)
		}
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	for _, key := range order {
		members := groups[key]
		folder := p.taken(&p.items[members[0]]).Local().Format("2006/2006-01")
		for n := 1; ; n++ {
			free := true
			rels := make([]string, len(members))
			for k, i := range members {
				it := &p.items[i]
				name := it.base
				if n > 1 {
					name = fmt.Sprintf("%s (%d)%s", stem(name), n, path.Ext(name))
				}
				rels[k] = folder + "/" + name
				lower := strings.ToLower(rels[k])
				if owner, ok := used[lower]; ok && owner != it.phone {
					free = false
					break
				}
				// A file of the same size may be ours from a run that was cut
				// short; its content is compared before it is trusted.
				if info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rels[k]))); err == nil && (!info.Mode().IsRegular() || info.Size() != it.size) {
					free = false
					break
				}
				used[lower] = it.phone
			}
			if free {
				for k, i := range members {
					p.items[i].rel = rels[k]
				}
				break
			}
			for k, i := range members {
				if rels[k] != "" && used[strings.ToLower(rels[k])] == p.items[i].phone {
					if r, ok := m.records[p.items[i].phone]; !ok || !strings.EqualFold(r.Rel, rels[k]) {
						delete(used, strings.ToLower(rels[k]))
					}
				}
			}
		}
		placed += len(members)
		if report != nil && (placed%100 == 0 || placed == total) {
			report(placed, total)
		}
	}
	if report != nil && placed != total {
		report(total, total)
	}
}
