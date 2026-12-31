package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"rollcall/internal/afc"
	"rollcall/internal/library"
	"rollcall/internal/phone"
	"rollcall/internal/win"
)

type mark byte

const (
	waiting mark = '.'
	arrived mark = '#'
	failed  mark = 'x'
	cloud   mark = 'o' // the album lists it, the phone does not have it
	reduced mark = 'r' // the phone only has a smaller copy
)

const tooBig = "big" // the reason for a file the drive cannot hold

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
	stamp  dbStamp   // the album database as it was when it was read
	sum    string    // what was in it
	saved  time.Time // when that was, for a count taken over from an earlier run
	cached bool      // taken over from an earlier run
	stale  bool      // the album may have changed since, so this count proves nothing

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

// redialed opens a new connection after one was lost. The phone may have been
// off the cable for a moment and be known under a new number since.
func redialed(ph *phone.Phone) (*afc.Conn, error) {
	p, err := phone.Find(ph.UDID)
	if err == nil {
		err = p.Prepare()
	}
	if err != nil {
		return nil, err
	}
	return p.Dial()
}

// each runs work for every index on several connections at once. A lost
// connection is opened again: counting a big album takes many minutes, and one
// hiccup must not send it back to the start.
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
			for try := 0; err != nil && try < 4; try++ {
				select {
				case <-quit:
					return
				case <-time.After(time.Duration(try) * time.Second):
				}
				c, err = redialed(ph)
			}
			if err != nil {
				stop(err)
				return
			}
			defer func() { c.Close() }()
			for i := range next {
				err := work(c, i)
				for try := 0; err != nil && try < 4; try++ {
					select {
					case <-quit:
						return
					case <-time.After(time.Duration(try) * time.Second):
					}
					fresh, lost := redialed(ph)
					if lost != nil {
						continue
					}
					c.Close()
					c = fresh
					err = work(c, i)
				}
				if err != nil {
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
	bytes int64 // of the album database, while it is being read
	size  int64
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

// scratch makes a temporary folder with room for size bytes: the album database
// of a very large library takes gigabytes, and the system drive may be full.
func scratch(size int64, near string) (string, error) {
	const spare = 64 << 20
	if free := win.Free(os.TempDir()); free >= 0 && free < size+spare {
		for up := near; ; up = filepath.Dir(up) {
			if info, err := os.Stat(up); err == nil && info.IsDir() {
				if win.Free(up) > size+spare {
					return os.MkdirTemp(up, ".rollcall-")
				}
				break
			}
			if up == filepath.Dir(up) {
				break
			}
		}
	}
	return os.MkdirTemp("", "rollcall")
}

// reading is the album database as it was at one moment.
type reading struct {
	lib    *library.Library
	stamp  dbStamp
	steady bool // false: the phone kept changing it, so photos may be missing from the list
}

// readLibrary reads the phone's album database, over the open connections if
// there are any. lost says that the phone is gone, err that the album is of no use.
func readLibrary(ph *phone.Phone, open []*afc.Conn, near string, report func(got, size int64)) (r *reading, lost, err error) {
	a, lost := openAlbum(ph, open...)
	if lost != nil {
		return nil, lost, nil
	}
	defer a.Close()
	r = &reading{}
	err = a.do(func(t *tap) (err error) { r.stamp, err = connDBStamp(t.c); return err })
	if err != nil {
		return nil, a.lost, err
	}
	size := r.stamp.Size + r.stamp.WalSize
	dir, err := scratch(size/4, near)
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	began := time.Now()
	r.lib, r.steady, err = library.Live(a, dir, report)
	switch {
	case err == nil:
		log.Printf("read the album in %s, steady %v", time.Since(began).Round(100*time.Millisecond), r.steady)
		return r, nil, nil
	case a.lost != nil, errors.Is(err, library.ErrUnknownSchema), errors.Is(err, fs.ErrNotExist):
		return nil, a.lost, err
	}
	log.Print("album list: ", err, "; copying the whole database instead")
	c := a.taps[0].c
	if err = r.copy(c, near, report); err != nil && c.Broken() {
		return nil, err, nil
	}
	return r, nil, err
}

// copy reads the album the slow way, from a copy of the whole database. The
// phone may be writing to it meanwhile, so a torn copy is tried again.
func (r *reading) copy(c *afc.Conn, near string, report func(got, size int64)) (err error) {
	r.lib, r.steady = nil, false
	for try := 0; try < 3; try++ {
		before, serr := connDBStamp(c)
		if serr != nil {
			return serr
		}
		dir, derr := scratch(before.Size+before.WalSize, near)
		if derr != nil {
			return derr
		}
		var got int64
		report(0, before.Size+before.WalSize)
		err = func() error {
			for _, end := range []string{"", "-wal", "-shm"} {
				err := fetch(c, albumFile+end, filepath.Join(dir, "Photos.sqlite"+end), func(n int64) {
					got += n
					report(got, before.Size+before.WalSize)
				})
				if err != nil && !(end != "" && errors.Is(err, afc.ErrNotFound)) {
					return err
				}
			}
			return nil
		}()
		var lib *library.Library
		if err == nil {
			lib, err = library.Read(filepath.Join(dir, "Photos.sqlite"))
		}
		os.RemoveAll(dir)
		if c.Broken() {
			return err
		}
		if err != nil {
			continue
		}
		r.lib, r.stamp = lib, before
		// New entries go to the -wal file, which is read last. Only when the
		// main file itself changed may the copy be half old and half new.
		after, err := connDBStamp(c)
		if err != nil {
			return err
		}
		if after.Size == before.Size && after.Mod == before.Mod {
			r.steady = true
			return nil
		}
	}
	if r.lib != nil {
		return nil
	}
	return err
}

// editable reports whether the phone rewrites this file in place when a photo is edited again.
func editable(name string) bool {
	return len(name) > 20 && strings.EqualFold(name[:20], "PhotoData/Mutations/") || strings.EqualFold(path.Ext(name), ".AAE")
}

// sameAs returns the files of photos that are still the very same as in an
// earlier count: same place, name, size and moment. The phone need not be asked
// about those again, which saves a quarter of an hour with half a million files.
// The place alone proves nothing: after a reset the phone starts again at IMG_0001.
func (p *plan) sameAs(lib *library.Library) map[string]*item {
	files := map[string]*item{}
	if p == nil || !p.known {
		return files
	}
	now := make(map[string]*library.Asset, len(lib.Assets))
	for i := range lib.Assets {
		now[strings.ToUpper(lib.Assets[i].Path())] = &lib.Assets[i]
	}
	for i := range p.photos {
		ph := &p.photos[i]
		a := now[strings.ToUpper(ph.Path())]
		if a == nil || ph.missing || ph.small || ph.Taken.IsZero() || ph.OriginalSize <= 0 ||
			!a.Taken.Equal(ph.Taken) || a.OriginalSize != ph.OriginalSize || a.OriginalName != ph.OriginalName {
			continue
		}
		for _, k := range ph.files {
			if it := &p.items[k]; it.size >= 0 && !editable(it.phone) {
				files[it.phone] = it
			}
		}
	}
	return files
}

// scan lists everything that has to end up on the computer. old is an earlier
// count of the same phone, or nil, and now the album if it was read just before.
// near is where the photos will go.
func scan(ph *phone.Phone, old *plan, now *reading, near string, progress func(scanProgress)) (*plan, error) {
	report := func(sp scanProgress) {
		if progress != nil {
			progress(sp)
		}
	}
	p := &plan{known: true}
	report(scanProgress{stage: "library"})
	if now == nil {
		var lost, err error
		now, lost, err = readLibrary(ph, nil, near, func(got, size int64) {
			report(scanProgress{stage: "library", bytes: got, size: size})
		})
		if lost != nil {
			return nil, lost
		}
		if err != nil {
			log.Print("album list: ", err)
			now, p.known = &reading{lib: &library.Library{}, steady: true}, false
		}
	}
	if !now.steady {
		log.Print("album list: the phone kept changing it while it was read")
		p.stale = true
	}
	lib := now.lib
	p.stamp, p.sum, p.shared, p.sent = now.stamp, lib.Sum, lib.Shared, lib.Sent
	c, err := ph.Dial()
	if err != nil {
		return nil, err
	}
	defer c.Close()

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
	var same map[string]*item
	if p.known {
		same = old.sameAs(lib)
	}
	var toStat []int
	done := 0
	for i := range found {
		if it := same[found[i].phone]; it != nil {
			keep[i], found[i].size, found[i].mod, found[i].made = true, it.size, it.mod, it.made
			done++
			continue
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
			own = shorten(stem(own), longest)
			name = own + path.Ext(it.phone)
			if rendered[it.phone] != "" {
				name = own + "_edited" + path.Ext(it.phone)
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

// longest is how long a name may be before anything is added to it: "_edited",
// a number, ".part". Windows stops at 255.
const longest = 200

func shorten(name string, most int) string {
	units := 0
	for i, r := range name {
		if units += max(utf16.RuneLen(r), 1); units > most {
			return name[:i]
		}
	}
	return name
}

// clean makes a phone file name safe for Windows.
func clean(name string) string {
	if ext := path.Ext(name); len(ext) < 20 {
		name = shorten(stem(name), longest+10) + ext
	} else {
		name = shorten(name, longest+10)
	}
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

// shelf knows what is in the folders on this computer. Windows is asked once
// per folder: once per file takes minutes with hundreds of thousands of them.
type shelf struct {
	root    string
	folders map[string]map[string]int64
}

// look returns the size of a file, or -1 if something other than a file has that name.
func (s *shelf) look(rel string) (size int64, there bool) {
	dir, name := path.Split(rel)
	key := strings.ToLower(dir)
	files, seen := s.folders[key]
	if !seen {
		files = map[string]int64{}
		entries, _ := os.ReadDir(filepath.Join(s.root, filepath.FromSlash(dir)))
		for _, e := range entries {
			size := int64(-1)
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
				size = info.Size()
			}
			files[strings.ToLower(e.Name())] = size
		}
		s.folders[key] = files
	}
	size, there = files[strings.ToLower(name)]
	return size, there
}

// place gives every file its spot under root. Files that belong together get
// the same name, and nothing that is already there is ever overwritten.
// largest is the biggest file the drive can hold, 0 for no limit.
func (p *plan) place(root string, m *manifest, largest int64, report func(done, total int)) {
	used := map[string]string{} // lower-case relative path -> phone path
	for phonePath, r := range m.records {
		used[strings.ToLower(r.Rel)] = phonePath
	}
	disk := &shelf{root, map[string]map[string]int64{}}
	groups := map[string][]int{}
	order := []string{}
	total, placed := len(p.items), 0
	told := time.Now()
	tell := func(n int) {
		placed += n
		if report != nil && (placed == total || time.Since(told) > 50*time.Millisecond) {
			told = time.Now()
			report(placed, total)
		}
	}
	if report != nil {
		report(0, total)
	}
	for i := range p.items {
		it := &p.items[i]
		it.state, it.why, it.rel, it.hash = waiting, "", "", ""
		if it.size < 0 {
			it.state, it.why = failed, "stat"
		}
		if r, ok := m.records[it.phone]; ok && r.Size >= 0 && r.Size == it.size && r.Mod == it.mod.UnixNano() {
			it.rel = r.Rel
			size, there := disk.look(r.Rel)
			if there && size < 0 { // a file the system keeps elsewhere, say in OneDrive
				if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(r.Rel))); err == nil {
					size = info.Size()
				}
			}
			if there && size == it.size {
				it.state, it.hash = arrived, r.SHA
			}
		}
		if it.state != arrived && largest > 0 && it.size > largest {
			it.state, it.why = failed, tooBig
		}
		if it.rel != "" {
			tell(1)
			continue
		}
		key := it.phone
		if it.owner >= 0 {
			key = "#" + itoa(it.owner)
		}
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	// Many photos can have the same name in the same month ("image.jpg"). The
	// numbers that were found taken for one are not tried again for the next.
	first := map[string]int{}
	for _, key := range order {
		members := groups[key]
		own := map[string]bool{}
		for _, i := range members { // two files of one photo never share a name
			it := &p.items[i]
			for n, base := 2, it.base; own[strings.ToLower(it.base)]; n++ {
				it.base = fmt.Sprintf("%s_%d%s", stem(base), n, path.Ext(base))
			}
			own[strings.ToLower(it.base)] = true
		}
		folder := p.taken(&p.items[members[0]]).Local().Format("2006/2006-01")
		same := folder + "/" + strings.ToLower(p.items[members[0]].base)
		skipped := false // a number whose file may belong to a photo further down
		for n := max(first[same], 1); ; n++ {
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
				if size, there := disk.look(rels[k]); there && size != it.size {
					free, skipped = false, true
					break
				}
				used[lower] = it.phone
			}
			if free {
				for k, i := range members {
					p.items[i].rel = rels[k]
				}
				if !skipped {
					first[same] = n + 1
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
		tell(len(members))
	}
}
