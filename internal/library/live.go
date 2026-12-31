package library

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ncruces/go-sqlite3/vfs/readervfs"
)

// Source is the album database on the phone, which goes on writing to it. The
// files are named by what follows "Photos.sqlite": nothing, or "-wal". A file
// that is not there is fs.ErrNotExist.
type Source interface {
	Stat(end string) (size int64, mod time.Time, err error)
	// ReadAt works on several goroutines at once. It returns less than asked
	// for only where the file ends.
	ReadAt(end string, b []byte, off int64) (int, error)
	// Lanes is how many of them are worth it for so many bytes.
	Lanes(bytes int64) int
}

// Live reads the album without copying the whole database, of which it needs
// only a few percent. A phone on a charger looks through its photos and writes
// to the database all the time, so a copy that takes a minute is never whole.
//
// SQLite first adds changes to a journal, the -wal file, and moves them to the
// main file later. The main file, however long it took to read, together with
// everything the journal got until after that is therefore as good as a copy
// made in one instant.
//
// Every few megabytes the journal starts over. It is looked at so often that
// next to nothing can pass by unseen then. The inner pages of the tables and
// the last ones, where new photos go, are read again nevertheless: they show
// whether anything was added or moved.
//
// steady is false when that never came to an end. The list may have gaps then.
func Live(src Source, dir string, report func(got, all int64)) (lib *Library, steady bool, err error) {
	store, err := os.CreateTemp(dir, "album")
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(store.Name())
	defer store.Close()
	l := &live{src: src, store: store, report: report, main: map[uint32]place{}, was: map[uint32]int64{}}
	for round := 0; round < 30; round++ {
		// Nothing is on its way now, so whatever was read, the journal has every
		// change to it from here on.
		l.fresh = 0
		if err := l.follow(); err != nil {
			return nil, false, err
		}
		err = l.gather()
		if err == nil && l.fresh == 0 {
			lib, err = l.read(read)
		}
		if l.lost != nil {
			return nil, false, l.lost
		}
		if l.fresh == 0 {
			return lib, true, err
		}
	}
	if lib, err = l.read(read); l.lost != nil {
		err = l.lost
	}
	return lib, false, err
}

// place is where a page is in the store.
type place struct {
	at    int64
	turn  int  // how often the journal had started over when it was read
	inner bool // it only says where other pages of the table are
}

type live struct {
	src    Source
	report func(got, all int64)
	lost   error // reading from the phone failed
	page   int64

	mu    sync.Mutex // for everything below while fetch is running
	store *os.File   // pages from the phone, one after the other
	end   int64
	size  int64 // of the main file
	mod   time.Time
	main  map[uint32]place // pages of the main file
	fresh int              // pages read since the journal was last looked at
	turn  int

	was  map[uint32]int64 // inner pages as they were when the pages below them were read
	sure map[uint32]bool  // inner pages looked at since the journal started over
	last map[uint32]bool  // the pages at the end of each table, on every level

	// The journal up to the last complete change.
	head   [32]byte         // zero if there is none
	pages  map[uint32]place // the newest copy of each page in it
	next   int64            // the first byte after that change
	sum    [2]uint32
	length uint32 // of the database in pages, 0 if the journal is empty
}

func (l *live) readHead() (h [32]byte, err error) {
	n, err := l.src.ReadAt("-wal", h[:], 0)
	if errors.Is(err, fs.ErrNotExist) {
		return [32]byte{}, nil
	}
	if order := byteOrder(h); n < len(h) || order == nil ||
		checksum(order, [2]uint32{}, h[:24]) != [2]uint32{binary.BigEndian.Uint32(h[24:]), binary.BigEndian.Uint32(h[28:])} {
		return [32]byte{}, err // empty, or being written this very moment
	}
	return h, err
}

// follow takes over what the journal got since the last time.
func (l *live) follow() error {
	for try := 0; try < 20; try++ {
		h, err := l.readHead()
		if err != nil {
			return err
		}
		if l.pages == nil || h != l.head || h == [32]byte{} {
			size, mod, err := l.src.Stat("")
			if err != nil {
				return err
			}
			l.mu.Lock()
			switch {
			case l.pages == nil || h != l.head:
				l.startOver(h)
			case size != l.size || !mod.Equal(l.mod): // changed without a journal: that proves nothing
				l.startOver(h)
				clear(l.main)
				clear(l.was)
			}
			l.size, l.mod = size, mod
			l.mu.Unlock()
		}
		if h == [32]byte{} {
			return nil
		}
		size, _, err := l.src.Stat("-wal")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if size > l.next {
			data := make([]byte, size-l.next)
			n, err := l.src.ReadAt("-wal", data, l.next)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			l.mu.Lock()
			err = l.add(data[:n])
			l.mu.Unlock()
			if err != nil {
				return err
			}
		}
		if now, err := l.readHead(); err != nil {
			return err
		} else if now == h {
			return nil
		}
	}
	return errors.New("library: the journal never stands still")
}

// startOver begins with a new journal. All of the old one is in the main file by now.
func (l *live) startOver(h [32]byte) {
	for p := range l.pages {
		delete(l.main, p)
	}
	for p, at := range l.main {
		if at.inner {
			delete(l.main, p)
		}
	}
	for p := range l.last {
		delete(l.main, p)
	}
	delete(l.main, 1)
	l.turn++
	l.sure, l.last = map[uint32]bool{}, map[uint32]bool{}
	l.head, l.pages, l.next, l.length = h, map[uint32]place{}, 32, 0
	if h != [32]byte{} {
		l.sum = checksum(byteOrder(h), [2]uint32{}, h[:24])
	}
}

func byteOrder(head [32]byte) binary.ByteOrder {
	switch binary.BigEndian.Uint32(head[:]) {
	case 0x377f0682:
		return binary.LittleEndian
	case 0x377f0683:
		return binary.BigEndian
	}
	return nil
}

func checksum(order binary.ByteOrder, sum [2]uint32, b []byte) [2]uint32 {
	for ; len(b) >= 8; b = b[8:] {
		sum[0] += order.Uint32(b) + sum[1]
		sum[1] += order.Uint32(b[4:]) + sum[0]
	}
	return sum
}

// add takes over the complete changes in data, which starts at l.next.
func (l *live) add(data []byte) error {
	page := int64(binary.BigEndian.Uint32(l.head[8:]))
	if page < 512 || page > 65536 || page&(page-1) != 0 {
		return errors.New("library: odd page size")
	}
	start, sum, order := l.next, l.sum, byteOrder(l.head)
	var change []int64
	for at := int64(0); at+24+page <= int64(len(data)); at += 24 + page {
		f, body := data[at:at+24], data[at+24:at+24+page]
		if !bytes.Equal(f[8:16], l.head[16:24]) {
			break
		}
		sum = checksum(order, checksum(order, sum, f[:8]), body)
		if sum != [2]uint32{binary.BigEndian.Uint32(f[16:]), binary.BigEndian.Uint32(f[20:])} {
			break
		}
		change = append(change, at)
		length := binary.BigEndian.Uint32(f[4:])
		if length == 0 {
			continue // more of the same change follows
		}
		for _, at := range change {
			where, err := l.keep(data[at+24 : at+24+page])
			if err != nil {
				return err
			}
			l.pages[binary.BigEndian.Uint32(data[at:])] = where
		}
		change = change[:0]
		l.length, l.sum, l.next = length, sum, start+at+24+page
	}
	return nil
}

func (l *live) keep(b []byte) (place, error) {
	p := place{at: l.end, turn: l.turn, inner: b[0] == 5}
	l.end += int64(len(b))
	_, err := l.store.WriteAt(b, p.at)
	return p, err
}

var lives atomic.Int64

// read lets SQLite look at the pages as they are now.
func (l *live) read(look func(*sql.DB) (*Library, error)) (*Library, error) {
	name := fmt.Sprintf("album%d", lives.Add(1))
	readervfs.Create(name, l)
	defer readervfs.Delete(name)
	db, err := sql.Open("sqlite3", "file:"+name+"?vfs=reader")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return look(db)
}

func (l *live) Size() (int64, error) {
	if l.length > 0 {
		return int64(l.length) * int64(binary.BigEndian.Uint32(l.head[8:])), nil
	}
	return l.size, nil
}

// ReadAt is where SQLite gets its pages.
func (l *live) ReadAt(p []byte, off int64) (n int, err error) {
	if l.page == 0 {
		if err := l.measure(); err != nil {
			return 0, err
		}
	}
	size, _ := l.Size()
	for n < len(p) {
		if off >= size {
			return n, io.EOF
		}
		b, err := l.get(uint32(off/l.page) + 1)
		if err != nil {
			return n, err
		}
		if off/l.page == 0 { // so that SQLite does not look for a journal
			b[18], b[19] = 1, 1
		}
		k := copy(p[n:], b[off%l.page:])
		n, off = n+k, off+int64(k)
	}
	return n, nil
}

func (l *live) measure() error {
	var h [100]byte
	if _, err := l.src.ReadAt("", h[:], 0); err != nil {
		l.lost = err
		return err
	}
	page := int64(binary.BigEndian.Uint16(h[16:]))
	if page == 1 {
		page = 65536
	}
	if string(h[:15]) != "SQLite format 3" || page < 512 || page&(page-1) != 0 {
		return errors.New("library: not a database")
	}
	l.page = page
	return nil
}

func (l *live) find(page uint32) (p place, ok bool) {
	if p, ok = l.pages[page]; !ok {
		p, ok = l.main[page]
	}
	return p, ok
}

func (l *live) get(page uint32) ([]byte, error) {
	p, ok := l.find(page)
	if !ok {
		if err := l.fetch([]uint32{page}, nil); err != nil {
			return nil, err
		}
		if p, ok = l.find(page); !ok {
			return nil, io.ErrUnexpectedEOF
		}
	}
	b := make([]byte, l.page)
	_, err := l.store.ReadAt(b, p.at)
	return b, err
}

// fetch reads pages of the main file, neighbours in one go, and keeps an eye on
// the journal meanwhile.
func (l *live) fetch(pages []uint32, progress func(done int)) error {
	type part struct{ at, size, pages int64 }
	const most, gap = 1 << 20, 32 << 10
	slices.Sort(pages)
	var parts []part
	for _, p := range pages {
		at := int64(p-1) * l.page
		if n := len(parts); n > 0 {
			if last := &parts[n-1]; at <= last.at+last.size+gap && at+l.page-last.at <= most {
				last.size = at + l.page - last.at
				last.pages++
				continue
			}
		}
		parts = append(parts, part{at, l.page, 1})
	}

	var wg sync.WaitGroup
	next, quit := make(chan part), make(chan struct{})
	var once sync.Once
	stop := func(err error) { once.Do(func() { l.lost = err; close(quit) }) }
	done := 0
	work := func(p part) error {
		b := make([]byte, p.size)
		for {
			l.mu.Lock()
			turn := l.turn
			l.mu.Unlock()
			n, err := l.src.ReadAt("", b, p.at)
			if err != nil {
				return err
			}
			l.mu.Lock()
			if turn != l.turn { // it may be older than what the new journal builds on
				l.mu.Unlock()
				continue
			}
			for i := int64(0); i+l.page <= int64(n); i += l.page {
				where, err := l.keep(b[i : i+l.page])
				if err != nil {
					l.mu.Unlock()
					return err
				}
				l.main[uint32((p.at+i)/l.page)+1] = where
				l.fresh++
			}
			done += int(p.pages)
			if progress != nil {
				progress(done)
			}
			l.mu.Unlock()
			return nil
		}
	}
	for range min(l.src.Lanes(int64(len(pages))*l.page), len(parts)) {
		wg.Go(func() {
			for p := range next {
				if err := work(p); err != nil {
					stop(err)
					return
				}
			}
		})
	}
	watched := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-ended:
				return
			case <-time.After(400 * time.Millisecond):
				if err := l.follow(); err != nil {
					stop(err)
					return
				}
			}
		}
	}()
feed:
	for _, p := range parts {
		select {
		case next <- p:
		case <-quit:
			break feed
		}
	}
	close(next)
	wg.Wait()
	close(ended)
	<-watched
	return l.lost
}

// gather fetches the two tables. SQLite would ask for one page after the other,
// which takes far longer.
func (l *live) gather() error {
	var level []uint32
	if _, err := l.read(func(db *sql.DB) (_ *Library, err error) {
		level, err = firstPages(db)
		return nil, err
	}); err != nil {
		return err
	}
	for _, p := range level {
		l.last[p] = true
	}
	turn := l.turn
	for depth := 0; len(level) > 0 && depth < 20; depth++ {
		var missing, below []uint32
		for _, p := range level {
			if _, ok := l.find(p); !ok {
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 {
			have, all := len(level)-len(missing), len(level)
			if err := l.fetch(missing, func(done int) {
				if l.report != nil && all > 250 {
					l.report(int64(have+done)*l.page, int64(all)*l.page)
				}
			}); err != nil {
				return err
			}
			if turn != l.turn {
				return nil // from the top, with the new journal
			}
		}
		for _, p := range level {
			at, ok := l.find(p)
			if !ok {
				return errors.New("library: a page beyond the end")
			}
			if !at.inner {
				continue
			}
			b, err := l.get(p)
			if err != nil {
				return err
			}
			kids := children(b)
			if !l.sure[p] {
				l.sure[p] = true
				if before, ok := l.was[p]; !ok || !l.equal(before, b) {
					// Pages below were added, moved or taken away.
					for _, k := range kids {
						if at, ok := l.main[k]; ok && at.turn != l.turn {
							delete(l.main, k)
						}
					}
				}
			}
			l.was[p] = at.at
			if l.last[p] && len(kids) > 0 {
				l.last[kids[len(kids)-1]] = true
			}
			below = append(below, kids...)
		}
		level = below
	}
	return nil
}

func (l *live) equal(at int64, b []byte) bool {
	old := make([]byte, len(b))
	_, err := l.store.ReadAt(old, at)
	return err == nil && bytes.Equal(old, b)
}

// children lists the pages below an inner page of a table.
func children(b []byte) (pages []uint32) {
	cells := int(binary.BigEndian.Uint16(b[3:]))
	for i := 0; i < cells && 14+2*i <= len(b); i++ {
		if at := int(binary.BigEndian.Uint16(b[12+2*i:])); at+4 <= len(b) {
			pages = append(pages, binary.BigEndian.Uint32(b[at:]))
		}
	}
	pages = append(pages, binary.BigEndian.Uint32(b[8:]))
	return slices.DeleteFunc(pages, func(p uint32) bool { return p == 0 })
}
