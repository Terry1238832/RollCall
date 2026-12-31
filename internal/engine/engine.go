// Package engine counts what is in the phone's album, copies it, checks every
// file, and only says "all here" when every entry of the album is accounted for.
package engine

import (
	"cmp"
	"context"
	"errors"
	"hash"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/phone"
	"rollcall/internal/win"
)

type Year struct {
	Year    int    `json:"year"`
	Count   int    `json:"count"`
	Arrived int    `json:"arrived"`
	Cells   string `json:"cells"`
}

// State is everything the window shows.
type State struct {
	Phase     string `json:"phase"`
	Phone     string `json:"phone"`
	Known     bool   `json:"known"`
	Found     int    `json:"found"`
	ScanStage string `json:"scanStage,omitempty"` // "library", "folders", "files", "edits", "stat", "match"
	ScanDone  int    `json:"scanDone,omitempty"`
	ScanTotal int    `json:"scanTotal,omitempty"`
	ScanBytes int64  `json:"scanBytes,omitempty"` // of the album database
	ScanSize  int64  `json:"scanSize,omitempty"`
	Again     bool   `json:"again,omitempty"` // counting once more at the end of an export
	Total     int    `json:"total"`
	Videos    int    `json:"videos"`
	Arrived   int    `json:"arrived"`
	Cloud     int    `json:"cloud"`
	Reduced   int    `json:"reduced"`
	Small     int    `json:"small"` // the phone only has a smaller copy, copied or not
	Failed    int    `json:"failed"`
	Extras    int    `json:"extras"`  // files with problems that are not album entries
	Files     int    `json:"files"`   // files on this computer, for the progress of a check
	Todo      int    `json:"todo"`    // files that can still be copied
	Loose     int    `json:"loose"`   // files on the phone the album does not list
	Shared    int    `json:"shared"`  // shared-album entries, not counted
	Sent      int    `json:"sent"`    // sent in Messages, never saved to the library; not counted
	Hidden    int    `json:"hidden"`  // in the Hidden album; counted and copied
	Bursts    int    `json:"bursts"`  // burst frames nobody picked; counted and copied
	Changed   int    `json:"changed"` // copies found damaged by the last check
	TooBig    int    `json:"tooBig"`  // files the drive cannot hold (FAT32)

	Bytes     int64   `json:"bytes"`
	Need      int64   `json:"need"`
	Speed     float64 `json:"speed"`
	InstSpeed float64 `json:"instSpeed,omitempty"`
	PeakSpeed float64 `json:"peakSpeed,omitempty"`
	Checking  bool    `json:"checking,omitempty"` // all active workers are reading back from disk
	Left      int     `json:"left"`               // seconds
	Seen      int64   `json:"seen,omitempty"`     // bytes read by the running check
	SeenOf    int64   `json:"seenOf,omitempty"`
	Tail      int     `json:"tail"`             // files this copy still has to finish
	Rest      int64   `json:"rest"`             // bytes this copy still has to fetch
	Now       *Now    `json:"now"`              // the biggest file on its way
	Active    []Now   `json:"active,omitempty"` // all files currently in flight, largest first

	Dest       string `json:"dest"`
	Free       int64  `json:"free"`
	Room       int64  `json:"room,omitempty"` // what the export needs, when there is not enough
	OneDrive   bool   `json:"oneDrive"`
	Pause      string `json:"pause"`
	Error      string `json:"error"`
	Report     bool   `json:"report"`
	Complete   bool   `json:"complete"`
	Cached     bool   `json:"cached,omitempty"` // the count was taken over from an earlier run
	Stale      bool   `json:"stale,omitempty"`  // the album may have changed since the count
	PerCell    int    `json:"perCell"`
	Album      int64  `json:"album"`      // which Album goes with this wall
	ActiveCell int    `json:"activeCell"` // current wall square index being copied, or -1
	Years      []Year `json:"years"`
}

// Now is a file on its way: first it comes over, then it is read back and checked.
type Now struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Got     int64  `json:"got"`
	Back    int64  `json:"back"`
	Check   bool   `json:"check"`
	Loose   bool   `json:"loose"`             // the album does not list it
	Stalled bool   `json:"stalled,omitempty"` // no new bytes for >3.5s while waiting on phone
	Retry   int    `json:"retry,omitempty"`   // retry attempt number (>0 when retrying)
	Cell    int    `json:"cell"`              // wall square index, or -1 for loose files
}

// flight is one file on its way. It outlives a lost connection, so that a long
// video goes on where it stopped instead of from the start.
type flight struct {
	item      int
	got, back atomic.Int64
	check     atomic.Bool
	lastAt    atomic.Int64 // unix milliseconds of last byte progress
	retry     atomic.Int32

	out  *os.File // nil unless part of the file is on this computer
	part string
	sum  hash.Hash
	size int64
	mod  int64
}

type Engine struct {
	Timeout time.Duration
	Poll    time.Duration
	Workers int
	NoCache bool   // look at everything on the phone again ("Count again")
	Cache   string // folder that keeps the last count of each phone, or ""

	// Recall and Remember keep each phone's folder between runs. Both may be nil.
	Recall   func(udid string) string
	Remember func(udid, folder string)

	mu        sync.Mutex
	phase     string
	err       string
	pause     string
	found     int
	scanStage string
	scanDone  int
	scanTotal int
	scanBytes int64
	scanSize  int64
	again     bool
	phone     *phone.Phone
	plan      *plan
	manifest  *manifest
	root      string
	parent    string
	changed   int
	report    string
	lastNote  string
	speed     float64
	instSpeed float64
	peakSpeed float64
	pace      float64 // like speed, but steady enough to tell how long it will take
	free      int64
	freeAt    time.Time
	asking    bool  // someone is finding out how much is free
	block     int64 // what the drive rounds file sizes up to
	room      int64
	moved     bool     // files changed on the phone after the count
	now       *reading // the album as it was seen at the end of an export
	cancel    context.CancelFunc
	flights   map[*flight]bool

	bytes    atomic.Int64
	seen     atomic.Int64
	seenOf   int64
	waiting  atomic.Int32
	lastCell atomic.Int32
}

// New starts looking for a phone. parent is the folder that gets one subfolder per phone.
func New(parent string) *Engine {
	e := &Engine{Timeout: 15 * time.Second, Poll: time.Second, Workers: 2, phase: "plug", parent: parent, flights: map[*flight]bool{}}
	e.lastCell.Store(-1)
	return e
}

func (e *Engine) setPause(why string) {
	e.mu.Lock()
	e.pause = why
	e.mu.Unlock()
}

// note writes to the log, leaving out repeats of the same line.
func (e *Engine) note(line string) {
	e.mu.Lock()
	repeat := e.lastNote == line
	e.lastNote = line
	e.mu.Unlock()
	if !repeat {
		log.Print(line)
	}
}

func (e *Engine) setPhase(p string) {
	e.mu.Lock()
	e.phase = p
	e.mu.Unlock()
}

func (e *Engine) setScan(sp scanProgress) {
	e.mu.Lock()
	e.scanStage, e.scanDone, e.scanTotal, e.scanBytes, e.scanSize = sp.stage, sp.done, sp.total, sp.bytes, sp.size
	e.found = max(e.found, sp.found)
	e.mu.Unlock()
}

// Run finds the phone and counts its album. It returns once the count is done.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		p, err := phone.Find("")
		if err == nil {
			err = p.Prepare()
		}
		if err == nil {
			e.mu.Lock()
			e.phase, e.phone, e.found, e.err = "reading", p, 0, ""
			e.mu.Unlock()
			e.setScan(scanProgress{stage: "library"})
			awake := win.KeepAwake()
			root := filepath.Join(e.parent, clean(p.Name))
			if e.Recall != nil {
				if known := e.Recall(p.UDID); known != "" {
					root = known
				}
			}
			m := openManifest(root, p.UDID)
			var pl *plan
			if pl, err = e.count(p, m, root); err == nil && ctx.Err() == nil {
				e.adopt(p, pl, m, root, "ready")
				s := e.State()
				log.Printf("%s, iOS %s: album known %v, cached %v, stale %v, %d entries, %d files, %d not on the phone, %d reduced, %d not listed, %d shared, %d sent in Messages", p.Model, p.IOS, s.Known, s.Cached, s.Stale, s.Total, len(pl.items), s.Cloud, s.Small, s.Loose, s.Shared, s.Sent)
			}
			awake()
			if err == nil {
				return
			}
		}
		e.note(err.Error())
		switch {
		case errors.Is(err, phone.ErrNoDriver):
			e.setPhase("driver")
		case errors.Is(err, phone.ErrLocked):
			e.setPhase("locked")
		case errors.Is(err, phone.ErrTrust):
			e.setPhase("trust")
		case errors.Is(err, phone.ErrDenied):
			e.setPhase("denied")
		default:
			e.setPhase("plug")
		}
		select {
		case <-ctx.Done():
		case <-time.After(e.Poll):
		}
	}
}

// manyLeft is when going on at once is worth more than an up-to-date count.
var manyLeft = 500

// count finds out what is on the phone. While the album has not changed since
// the last count, that one is used again. With a lot left to copy it is used
// even if the album did change, and the export counts again when it is through.
func (e *Engine) count(p *phone.Phone, m *manifest, root string) (*plan, error) {
	var old *plan
	var now *reading
	if !e.NoCache {
		old = loadScanCache(e.Cache, p.UDID)
	}
	if old != nil {
		stamp, err := phoneDBStamp(p)
		if err != nil {
			return nil, err
		}
		same, left := old.stamp.Size > 0 && stamp == old.stamp, m.left(old)
		if !same && old.sum != "" {
			// A phone on a charger writes to the database all the time. What
			// counts is whether the photos in it are still the same.
			var lost error
			now, lost, err = readLibrary(p, nil, root, func(got, size int64) {
				e.setScan(scanProgress{stage: "library", bytes: got, size: size})
			})
			if lost != nil {
				return nil, lost
			}
			if err != nil {
				now = nil
			} else if same = now.steady && now.lib.Sum == old.sum; same {
				old.stamp = now.stamp
			}
		}
		if same || left > manyLeft {
			old.cached, old.stale = true, !same
			log.Printf("went on with the count from %s ago (album unchanged: %v, %d files left)", time.Since(old.saved).Round(time.Second), same, left)
			return old, nil
		}
	}
	pl, err := scan(p, old, now, root, e.setScan)
	if err == nil {
		if err := saveScanCache(e.Cache, p.UDID, pl); err != nil {
			log.Print("the count could not be kept: ", err)
		}
	}
	return pl, err
}

var driveOf = win.Disk

// adopt makes pl the current count: it works out where every file goes in root
// and what is there already. That can take a while, so the window is told how
// far it is, and nothing is locked meanwhile.
func (e *Engine) adopt(p *phone.Phone, pl *plan, m *manifest, root, phase string) {
	block, largest := driveOf(root)
	free := win.Free(root)
	pl.place(root, m, largest, func(done, total int) {
		e.setScan(scanProgress{stage: "match", done: done, total: total, found: total})
	})
	var have int64
	for i := range pl.items {
		if pl.items[i].state == arrived {
			have += pl.items[i].size
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.phone, e.plan, e.manifest, e.root, e.phase = p, pl, m, root, phase
	e.changed, e.err, e.report, e.room = 0, "", "", 0
	e.block, e.free, e.freeAt = block, free, time.Now()
	e.bytes.Store(have)
}

// Busy reports whether files are being copied or checked.
func (e *Engine) Busy() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.busy() }

func (e *Engine) busy() bool { return e.phase == "copying" || e.phase == "checking" || e.again }

// idle reports whether there is a count and nothing is being done with it.
func (e *Engine) idle() bool { return e.plan != nil && !e.busy() && e.phase != "reading" }

// Choose sets where the photos go: into a subfolder named after the phone, or
// straight into a folder that was used for this before.
func (e *Engine) Choose(dir string) {
	e.mu.Lock()
	if !e.idle() || dir == "" {
		e.mu.Unlock()
		return
	}
	root := dir
	if _, err := os.Stat(filepath.Join(dir, notes)); err != nil {
		e.parent, root = dir, filepath.Join(dir, clean(e.phone.Name))
	}
	p, pl := e.phone, e.plan
	e.root, e.phase, e.found = root, "reading", 0
	e.scanStage, e.scanDone, e.scanTotal = "match", 0, len(pl.items)
	e.mu.Unlock()
	if e.Remember != nil {
		e.Remember(p.UDID, root)
	}
	e.placeAnew(p, pl, root, "ready")
}

// placeAnew compares the current count with what is in root now. Placing a big
// album takes seconds. The count stays as it is for whoever looks at it until
// the new one is ready.
func (e *Engine) placeAnew(p *phone.Phone, pl *plan, root, phase string) {
	fresh := *pl
	fresh.items = append([]item(nil), pl.items...)
	e.adopt(p, &fresh, openManifest(root, p.UDID), root, phase)
}

// driveGone reports whether the drive itself is missing, not just the folder.
func driveGone(root string) bool {
	drive := filepath.VolumeName(root)
	if drive == "" {
		return false
	}
	_, err := os.Stat(drive + string(filepath.Separator))
	return err != nil
}

func (e *Engine) Folder() string { e.mu.Lock(); defer e.mu.Unlock(); return e.root }
func (e *Engine) ReportFile() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.report
}

func (e *Engine) Stop() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Copy brings over everything that is still missing. lang is for the report.
func (e *Engine) Copy(lang string) {
	e.mu.Lock()
	if !e.idle() {
		e.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.cancel, e.phase, e.err = cancel, "copying", ""
	p, pl, root := e.phone, e.plan, e.root
	e.lastCell.Store(-1)
	e.mu.Unlock()
	if driveGone(root) {
		e.mu.Lock()
		e.cancel, e.phase, e.err = nil, "ready", "disk"
		e.mu.Unlock()
		return
	}
	awake := win.KeepAwake()
	defer awake()
	// Hours may have passed since the folder was last looked at. Files that were
	// moved away meanwhile are not here any more, whatever was said before.
	e.placeAnew(p, pl, root, "copying")
	if e.Remember != nil {
		e.Remember(e.phone.UDID, e.Folder())
	}
	for n := 1; e.round(ctx, cancel, lang) && e.recount(lang, n == 3); n++ {
	}
}

// round copies what the current count still misses. It reports whether the
// album has to be counted once more before anything can be said about all of it.
func (e *Engine) round(ctx context.Context, cancel func(), lang string) (countAgain bool) {
	began := time.Now()
	defer func() {
		s := e.State()
		log.Printf("export ended after %s, %s %s: complete %v, %d of %d arrived, %d only in iCloud, %d reduced, %d failed, %d other files failed, %d files left", time.Since(began).Round(time.Second), s.Phase, s.Error, s.Complete, s.Arrived, s.Total, s.Cloud, s.Reduced, s.Failed, s.Extras, s.Todo)
	}()
	e.mu.Lock()
	var order []int
	var need int64
	add := func(i int) {
		it := &e.plan.items[i]
		if it.state == arrived || it.size < 0 || it.why == tooBig {
			return
		}
		it.state, it.why = waiting, ""
		order = append(order, i)
		need += (it.size + e.block - 1) / e.block * e.block
	}
	for _, ph := range e.plan.photos {
		for _, i := range ph.files {
			add(i)
		}
	}
	for i := range e.plan.items {
		if e.plan.items[i].owner < 0 {
			add(i)
		}
	}
	root := e.root
	if len(order) > 0 {
		need += 200 << 20
	}
	if free := win.Free(root); free >= 0 && free < need {
		e.err, e.phase, e.again, e.room, e.free, e.cancel = "space", "ready", false, need, free, nil
		e.mu.Unlock()
		return false
	}
	e.phase, e.again, e.err, e.pause, e.room, e.changed, e.report = "copying", false, "", "", 0, 0, ""
	e.speed, e.instSpeed, e.peakSpeed, e.pace = 0, 0, 0, 0
	e.lastCell.Store(-1)
	e.mu.Unlock()

	stopMeter := e.meter(&e.bytes)
	open, failure := e.bringAll(ctx, cancel, root, order)
	var again []int
	if failure == nil {
		again = e.unlucky(order)
	}
	if len(again) > 0 {
		// On a cable that keeps dropping, some file is always the unlucky one.
		// Nobody should have to come and press a button for that.
		log.Printf("%d files met a broken connection every time, trying them once more", len(again))
		for _, c := range open {
			c.Close()
		}
		open, failure = e.bringAll(ctx, cancel, root, again)
	}
	stopMeter()
	if e.moved {
		e.moved = false
		saveScanCache(e.Cache, e.phone.UDID, e.plan)
	}
	var now *reading
	changed := false
	if failure == nil && e.plan.known && !e.plan.stale {
		now, changed = e.albumChanged(open)
	}
	for _, c := range open {
		c.Close()
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.pause = ""
	if failure == nil {
		e.plan.stale = e.plan.stale || changed
		if e.plan.stale {
			e.lookAgain()
			e.now = now
			return true
		}
		e.finish(lang)
		return false
	}
	e.cancel, e.phase = nil, "ready"
	var local localError
	if errors.As(failure, &local) {
		log.Print("this computer: ", failure)
		e.err = "disk"
		if win.IsDiskFull(failure) {
			e.err = "space"
			e.room = 0
			for i := range e.plan.items {
				if it := &e.plan.items[i]; it.state == waiting {
					e.room += it.size
				}
			}
			e.free = win.Free(root)
		}
	}
	return false
}

// bringAll copies the files in order with a few workers at once. It returns the
// connections that are still open, and why the export cannot go on, if so.
func (e *Engine) bringAll(ctx context.Context, cancel func(), root string, order []int) (open []*afc.Conn, failure error) {
	queue := make(chan int)
	type end struct {
		c   *afc.Conn
		err error
	}
	ends := make(chan end, e.Workers)
	for w := 0; w < e.Workers; w++ {
		go func() {
			c, err := e.worker(ctx, root, queue)
			if err != nil {
				cancel()
			}
			ends <- end{c, err}
		}()
	}
	stopped := false
feed:
	for _, i := range order {
		select {
		case queue <- i:
		case <-ctx.Done():
			stopped = true
			break feed
		}
	}
	close(queue)
	for w := 0; w < e.Workers; w++ {
		one := <-ends
		if one.c != nil {
			open = append(open, one.c)
		}
		if one.err != nil && (failure == nil || errors.Is(failure, errStopped)) {
			failure = one.err
		}
	}
	if failure == nil && stopped {
		failure = errStopped // both workers happened to be between two files
	}
	return open, failure
}

// unlucky returns the files that only failed because the connection was lost each time.
func (e *Engine) unlucky(order []int) (again []int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, i := range order {
		if it := &e.plan.items[i]; it.state == failed && it.why == "connection" {
			it.state, it.why = waiting, ""
			again = append(again, i)
		}
	}
	return again
}

// lookAgain shows that the phone's album is being read once more. e.mu is held.
func (e *Engine) lookAgain() {
	e.phase, e.again, e.found = "reading", true, 0
	e.scanStage, e.scanDone, e.scanTotal, e.scanBytes, e.scanSize = "library", 0, 0, 0, 0
}

// albumChanged reports whether the album may be another one than the one that
// was counted, and how it is now if it had to be read for that. It asks over the
// connections that are still open, because a phone that was locked meanwhile
// lets nobody new in.
func (e *Engine) albumChanged(open []*afc.Conn) (now *reading, changed bool) {
	for _, c := range open {
		if stamp, err := connDBStamp(c); err == nil && stamp == e.plan.stamp {
			return nil, false
		}
	}
	e.mu.Lock()
	e.lookAgain()
	e.mu.Unlock()
	now, lost, err := readLibrary(e.phone, open, e.root, func(got, size int64) {
		e.setScan(scanProgress{stage: "library", bytes: got, size: size})
	})
	if err = cmp.Or(lost, err); err != nil {
		log.Print("looking at the album again: ", err)
		return nil, true
	}
	if !now.steady || now.lib.Sum == "" || now.lib.Sum != e.plan.sum {
		return now, true
	}
	e.plan.stamp = now.stamp
	return nil, false
}

// finish ends an export that got through its list. The caller holds the lock.
func (e *Engine) finish(lang string) {
	e.cancel, e.again, e.phase = nil, false, "done"
	if path, err := e.writeReport(lang); err == nil {
		e.report = path
	} else {
		log.Print("report: ", err)
	}
}

// recount reads the album once more after an export that went by an older
// count, and reports whether there is more to copy now. If the phone is gone,
// the export ends with what is known: everything from that older count. last
// ends it in any case, for a phone whose album never stands still.
func (e *Engine) recount(lang string, last bool) (more bool) {
	var p *phone.Phone
	var pl *plan
	var err error
	for try := 0; try < 3; try++ {
		if p, err = phone.Find(e.phone.UDID); err == nil {
			if err = p.Prepare(); err == nil {
				now := e.now
				e.now = nil
				if pl, err = scan(p, e.plan, now, e.root, e.setScan); err == nil {
					break
				}
			}
		}
		time.Sleep(e.Poll)
	}
	if err != nil {
		log.Print("counting again: ", err)
	} else {
		if err := saveScanCache(e.Cache, p.UDID, pl); err != nil {
			log.Print("the count could not be kept: ", err)
		}
		e.adopt(p, pl, openManifest(e.root, p.UDID), e.root, "reading")
		for i := range pl.items {
			more = more || pl.items[i].state == waiting
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if more = more && !last; !more {
		e.finish(lang)
	}
	return more
}

// Check reads every copy on this computer again and compares it with what the phone sent.
func (e *Engine) Check(lang string) {
	e.mu.Lock()
	if !e.idle() {
		e.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var list []int
	e.seenOf = 0
	e.seen.Store(0)
	for i := range e.plan.items { // in the order of the wall
		if it := &e.plan.items[i]; it.state == arrived {
			list = append(list, i)
			e.seenOf += it.size
		}
	}
	sort.SliceStable(list, func(a, b int) bool {
		x, y := e.plan.items[list[a]].owner, e.plan.items[list[b]].owner
		return uint(x) < uint(y) // what the album does not list comes last
	})
	before, root := e.phase, e.root
	e.cancel, e.phase, e.found, e.changed, e.err = cancel, "checking", 0, 0, ""
	e.speed, e.instSpeed, e.peakSpeed, e.pace = 0, 0, 0, 0
	e.lastCell.Store(-1)
	e.mu.Unlock()
	awake := win.KeepAwake()
	defer awake()
	stopMeter := e.meter(&e.seen)
	bad, away := 0, false
	for _, i := range list {
		it := &e.plan.items[i]
		var sum string
		var read atomic.Int64
		err := patiently(func() (err error) {
			e.seen.Add(-read.Swap(0))
			sum, err = hashFile(ctx, filepath.Join(root, filepath.FromSlash(it.rel)), &read, &e.seen)
			return err
		})
		if errors.Is(err, errStopped) {
			break
		}
		if err != nil {
			// With the drive gone every file would look damaged.
			if _, gone := os.Stat(filepath.Join(root, notes)); gone != nil {
				log.Print("check: ", err)
				away = true
				break
			}
		}
		e.mu.Lock()
		if e.found++; err != nil || sum != it.hash {
			log.Printf("check: %s is not what was copied (%v)", it.rel, err)
			bad++
			e.changed = bad
			// It is brought again, under a new name if need be: the damaged file
			// is left alone. The note keeps it from being trusted next time.
			it.state = waiting
			e.bytes.Add(-it.size)
			if err := e.manifest.add(record{Phone: it.phone, Size: -1, Mod: it.mod.UnixNano(), Rel: it.rel, SHA: "damaged"}); err != nil {
				log.Print("check: ", err)
			}
		}
		if it.owner >= 0 {
			e.lastCell.Store(int32(e.plan.groupOf[it.owner]))
		}
		e.mu.Unlock()
	}
	stopMeter()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel, e.changed, e.phase = nil, bad, before
	if bad > 0 {
		e.phase, e.report = "ready", ""
	}
	if away {
		e.err = "away"
	}
}

// meter measures how fast count grows until the returned function is called.
func (e *Engine) meter(count *atomic.Int64) func() {
	quit := make(chan struct{})
	go func() {
		last, at := count.Load(), time.Now()
		var active float64 // seconds, without the pauses
		for {
			select {
			case <-quit:
				return
			case <-time.After(500 * time.Millisecond):
			}
			now, bytes := time.Now(), count.Load()
			dt := now.Sub(at).Seconds()
			if dt <= 0 {
				continue
			}
			rate := max(float64(bytes-last)/dt, 0)
			last, at = bytes, now
			e.mu.Lock()
			checks := e.checksOnly()
			e.instSpeed = rate
			if e.speed == 0 {
				e.speed = rate
			} else if rate > 0 || !checks {
				e.speed = 0.7*e.speed + 0.3*rate
			}
			e.peakSpeed = max(e.peakSpeed, e.speed)
			// The average since the start at first, then of about the last two
			// minutes. Reading back counts too: it is part of how long it takes.
			if e.pause == "" && dt < 5 {
				active += dt
				e.pace += (rate - e.pace) * dt / min(active, 120)
			}
			e.mu.Unlock()
		}
	}()
	return func() { close(quit) }
}

// checksOnly reports whether every file on its way has already come over and is
// being read back. Nothing arrives then, which says nothing about the cable.
func (e *Engine) checksOnly() bool {
	for f := range e.flights {
		if !f.check.Load() {
			return false
		}
	}
	return len(e.flights) > 0
}

// State describes the current moment for the window.
func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := State{Phase: e.phase, Error: e.err, Pause: e.pause, Changed: e.changed, Report: e.report != "", Bytes: max(e.bytes.Load(), 0), PerCell: 1, ActiveCell: -1, Years: []Year{}, Again: e.again, Found: e.found}
	if e.phase == "reading" {
		s.ScanStage, s.ScanDone, s.ScanTotal, s.ScanBytes, s.ScanSize = e.scanStage, e.scanDone, e.scanTotal, e.scanBytes, e.scanSize
	}
	if e.phone != nil {
		s.Phone = e.phone.Name
	}
	if e.plan == nil || e.phase == "reading" {
		return s
	}
	p := e.plan
	s.Known, s.Shared, s.Sent, s.Dest, s.Total = p.known, p.shared, p.sent, e.root, len(p.photos)
	if time.Since(e.freeAt) > 3*time.Second && !e.asking {
		// A sleeping drive can take seconds to answer. The window does not wait for it.
		e.asking = true
		go func(root string) {
			free := win.Free(root)
			e.mu.Lock()
			if e.asking, e.freeAt = false, time.Now(); e.root == root {
				e.free = free
			}
			e.mu.Unlock()
		}(e.root)
	}
	s.Free, s.Room, s.OneDrive = e.free, e.room, strings.Contains(strings.ToLower(e.root), "onedrive")
	settled := true // no file, listed or not, is still outstanding
	for i := range p.items {
		it := &p.items[i]
		if it.owner < 0 {
			s.Loose++
			if it.state == failed {
				s.Extras++
			}
		}
		if it.state != arrived && it.why == tooBig {
			settled = false
			s.TooBig++
			continue
		}
		s.Need += max(it.size, 0)
		if it.state == arrived {
			s.Files++
			continue
		}
		settled = false
		if it.size >= 0 {
			s.Todo++
			if it.state == waiting {
				s.Tail++
				s.Rest += it.size
			}
		}
	}
	s.PerCell, s.Album = p.perCell, p.id
	rank := func(m mark) int { return strings.IndexByte("#ro.x", byte(m)) }
	var cells []byte
	for i, g := range p.groups {
		if i == 0 || g.year != s.Years[len(s.Years)-1].Year {
			if i > 0 {
				s.Years[len(s.Years)-1].Cells, cells = string(cells), nil
			}
			s.Years = append(s.Years, Year{Year: g.year})
		}
		s.Years[len(s.Years)-1].Count += g.to - g.from
		cell := arrived
		for k := g.from; k < g.to; k++ {
			ph := &p.photos[k]
			m := p.mark(ph)
			switch m {
			case arrived:
				s.Arrived++
				s.Years[len(s.Years)-1].Arrived++
			case cloud:
				s.Cloud++
			case reduced:
				s.Reduced++
			case failed:
				s.Failed++
			}
			if ph.small && !ph.missing {
				s.Small++
			}
			if ph.Hidden {
				s.Hidden++
			} else if ph.Burst {
				s.Bursts++
			}
			if ph.Video {
				s.Videos++
			}
			if rank(m) > rank(cell) {
				cell = m
			}
		}
		cells = append(cells, byte(cell))
	}
	if n := len(s.Years); n > 0 {
		s.Years[n-1].Cells = string(cells)
	}
	switch e.phase {
	default:
		s.Tail, s.Rest = 0, 0
	case "checking":
		s.Tail, s.Rest = 0, 0
		s.Seen, s.SeenOf = min(max(e.seen.Load(), 0), e.seenOf), e.seenOf
		s.ActiveCell, s.InstSpeed, s.PeakSpeed, s.Speed = int(e.lastCell.Load()), e.instSpeed, e.peakSpeed, e.speed
		s.Left = left(s.SeenOf-s.Seen, e.pace)
	case "copying":
		nowMs := time.Now().UnixMilli()
		for f := range e.flights {
			it := &p.items[f.item]
			if it.state != waiting {
				continue
			}
			got := min(f.got.Load(), it.size)
			s.Rest -= got
			cellIdx := -1
			if it.owner >= 0 && it.owner < len(p.groupOf) {
				cellIdx = p.groupOf[it.owner]
			}
			stalled := !f.check.Load() && nowMs-f.lastAt.Load() > 3500
			active := Now{Name: it.base, Size: it.size, Got: got, Back: min(f.back.Load(), it.size), Check: f.check.Load(), Loose: it.owner < 0, Stalled: stalled, Retry: int(f.retry.Load()), Cell: cellIdx}
			s.Active = append(s.Active, active)
			if s.Now == nil || it.size > s.Now.Size {
				n := active
				s.Now = &n
			}
		}
		// Active moving channels first, then largest first so the UI highlights live work.
		sort.Slice(s.Active, func(a, b int) bool {
			if s.Active[a].Stalled != s.Active[b].Stalled {
				return !s.Active[a].Stalled
			}
			if s.Active[a].Size != s.Active[b].Size {
				return s.Active[a].Size > s.Active[b].Size
			}
			return s.Active[a].Name < s.Active[b].Name
		})
		if c := int(e.lastCell.Load()); c >= 0 {
			s.ActiveCell = c
		} else {
			for _, a := range s.Active {
				if a.Cell >= 0 {
					s.ActiveCell = a.Cell
					break
				}
			}
		}
		s.Checking = e.checksOnly()
		s.PeakSpeed = e.peakSpeed
		if e.pause == "" {
			s.InstSpeed = e.instSpeed
		}
		if e.speed > 1 && e.pause == "" {
			s.Speed = e.speed
			s.Left = left(s.Rest, e.pace)
		}
	}
	// The one sentence this app exists for. Every entry of the album is on this
	// computer, original size, checked, and nothing else on the phone failed.
	// A count the album may have moved on from never claims that.
	s.Cached, s.Stale = p.cached, p.stale
	s.Complete = p.known && !p.stale && e.err != "away" && s.Total > 0 && s.Arrived == s.Total && s.Extras == 0 && settled
	return s
}

// left says how many seconds the rest takes at this pace.
func left(rest int64, pace float64) int {
	if pace < 1 {
		return 0
	}
	return int(float64(rest) / pace)
}
