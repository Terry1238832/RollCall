// Package engine counts what is in the phone's album, copies it, checks every
// file, and only says "all here" when every entry of the album is accounted for.
package engine

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rollcall/internal/phone"
	"rollcall/internal/win"
)

type Year struct {
	Year  int    `json:"year"`
	Count int    `json:"count"`
	Cells string `json:"cells"`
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
	ScanBytes int64  `json:"scanBytes,omitempty"`
	Total     int    `json:"total"`
	Videos  int    `json:"videos"`
	Arrived int    `json:"arrived"`
	Cloud   int    `json:"cloud"`
	Reduced int    `json:"reduced"`
	Small   int    `json:"small"` // the phone only has a smaller copy, copied or not
	Failed  int    `json:"failed"`
	Extras  int    `json:"extras"`  // files with problems that are not album entries
	Files   int    `json:"files"`   // files on this computer, for the progress of a check
	Todo    int    `json:"todo"`    // files that can still be copied
	Loose   int    `json:"loose"`   // files on the phone the album does not list
	Shared  int    `json:"shared"`  // shared-album entries, not counted
	Sent    int    `json:"sent"`    // sent in Messages, never saved to the library; not counted
	Hidden  int    `json:"hidden"`  // in the Hidden album; counted and copied
	Bursts  int    `json:"bursts"`  // burst frames nobody picked; counted and copied
	Changed int    `json:"changed"` // copies found damaged by the last check

	Bytes     int64   `json:"bytes"`
	Need      int64   `json:"need"`
	Speed     float64 `json:"speed"`
	InstSpeed float64 `json:"instSpeed,omitempty"`
	PeakSpeed float64 `json:"peakSpeed,omitempty"`
	Checking  bool    `json:"checking,omitempty"` // all active workers are reading back from disk
	Left      int     `json:"left"`               // seconds
	Tail      int     `json:"tail"`               // files this copy still has to finish
	Rest      int64   `json:"rest"`               // bytes this copy still has to fetch
	Now       *Now    `json:"now"`                // the biggest file on its way
	Active    []Now   `json:"active,omitempty"`   // all files currently in flight, largest first

	Dest       string `json:"dest"`
	Free       int64  `json:"free"`
	OneDrive   bool   `json:"oneDrive"`
	Pause      string `json:"pause"`
	Error      string `json:"error"`
	Report     bool   `json:"report"`
	Complete   bool   `json:"complete"`
	Cached     bool   `json:"cached,omitempty"`  // loaded from saved scan cache
	Stale      bool   `json:"stale,omitempty"`   // phone DB changed since cache was saved
	CachedAt   int64  `json:"cachedAt,omitempty"`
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

type flight struct {
	item      int
	got, back atomic.Int64
	check     atomic.Bool
	lastAt    atomic.Int64 // unix milliseconds of last byte progress
	retry     int
}

type Engine struct {
	Timeout time.Duration
	Poll    time.Duration
	Workers int
	NoCache bool // skip scan cache and manifest stat-skipping (used by explicit "Count again")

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
	cachedAt  time.Time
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
	free      int64
	freeAt    time.Time
	cancel    context.CancelFunc
	flights   map[*flight]bool

	bytes    atomic.Int64
	waiting  atomic.Int32
	lastCell atomic.Int32
	base     int64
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
	if p != "reading" {
		e.scanStage, e.scanDone, e.scanTotal, e.scanBytes = "", 0, 0, 0
	}
	e.mu.Unlock()
}

// Run finds the phone and counts its album. It returns once the count is done.
func (e *Engine) Run(ctx context.Context) {
	setScan := func(sp scanProgress) {
		e.mu.Lock()
		e.scanStage, e.scanDone, e.scanTotal, e.scanBytes = sp.stage, sp.done, sp.total, sp.bytes
		if sp.found > e.found {
			e.found = sp.found
		}
		e.mu.Unlock()
	}
	for ctx.Err() == nil {
		p, err := phone.Find("")
		if err == nil {
			if err = p.Prepare(); err == nil {
				e.mu.Lock()
				e.phase, e.phone, e.found, e.err = "reading", p, 0, ""
				e.scanStage, e.scanDone, e.scanTotal, e.scanBytes = "library", 0, 0, 0
				e.cachedAt = time.Time{}
				e.mu.Unlock()
				root := filepath.Join(e.parent, clean(p.Name))
				if e.Recall != nil {
					if known := e.Recall(p.UDID); known != "" {
						root = known
					}
				}
				m := openManifest(root, p.UDID)
				var pl *plan
				var cachedAt time.Time
				if !e.NoCache {
					if cached, savedAt, ok := loadScanCache(root, p.UDID); ok {
						stamp, serr := phoneDBStamp(p)
						if serr == nil {
							sameDB := cached.known && cached.stamp.Size > 0 && stamp == cached.stamp
							// Count how many items still need copying against the manifest.
							pending := 0
							for i := range cached.items {
								it := &cached.items[i]
								if it.size < 0 {
									continue
								}
								if r, ok := m.records[it.phone]; ok && r.Size == it.size && r.Mod == it.mod.UnixNano() {
									continue
								}
								pending++
							}
							// Use cache immediately if the phone DB is unchanged, or if there is
							// unfinished work to resume (marking stale so Complete waits for a recount).
							if sameDB || pending > 0 {
								cached.cached = true
								cached.stale = !sameDB
								pl, cachedAt = cached, savedAt
								log.Printf("loaded scan cache (%s old, sameDB %v, %d pending)", time.Since(savedAt).Round(time.Second), sameDB, pending)
							}
						}
					}
				}
				if pl == nil {
					var knownM *manifest
					if !e.NoCache && len(m.records) > 0 {
						knownM = m
					}
					pl, err = scan(p, knownM, setScan)
					if err == nil {
						_ = saveScanCache(root, p.UDID, pl)
					}
				}
				if err == nil {
					if ctx.Err() != nil {
						return
					}
					setScan(scanProgress{stage: "match", done: 0, total: len(pl.items), found: len(pl.items)})
					pl.place(root, m, func(done, total int) {
						setScan(scanProgress{stage: "match", done: done, total: total, found: len(pl.items)})
					})
					var have int64
					for i := range pl.items {
						if pl.items[i].state == arrived {
							have += pl.items[i].size
						}
					}
					e.mu.Lock()
					e.plan, e.manifest, e.root = pl, m, root
					e.changed, e.err, e.report, e.freeAt = 0, "", "", time.Time{}
					e.cachedAt = cachedAt
					e.bytes.Store(have)
					e.scanStage, e.scanDone, e.scanTotal, e.scanBytes = "", 0, 0, 0
					e.phase = "ready"
					e.mu.Unlock()
					s := e.State()
					log.Printf("%s, iOS %s: album known %v, cached %v, stale %v, %d entries, %d files, %d not on the phone, %d reduced, %d not listed, %d shared, %d sent in Messages", p.Model, p.IOS, s.Known, s.Cached, s.Stale, s.Total, len(pl.items), s.Cloud, s.Small, s.Loose, s.Shared, s.Sent)
					return
				}
			}
		}
		if err != nil {
			e.note(err.Error())
		}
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

// replan works out where files go in the chosen folder and what is there already.
func (e *Engine) replan() {
	e.manifest = openManifest(e.root, e.phone.UDID)
	e.plan.place(e.root, e.manifest, nil)
	e.changed, e.err, e.report, e.freeAt = 0, "", "", time.Time{}
	var have int64
	for i := range e.plan.items {
		if e.plan.items[i].state == arrived {
			have += e.plan.items[i].size
		}
	}
	e.bytes.Store(have)
}

// Busy reports whether files are being copied or checked.
func (e *Engine) Busy() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.busy() }

func (e *Engine) busy() bool { return e.phase == "copying" || e.phase == "checking" }

// Choose sets where the photos go: into a subfolder named after the phone, or
// straight into a folder that was used for this before.
func (e *Engine) Choose(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.plan == nil || e.busy() || dir == "" {
		return
	}
	e.root = dir
	if _, err := os.Stat(filepath.Join(dir, notes)); err != nil {
		e.parent, e.root = dir, filepath.Join(dir, clean(e.phone.Name))
	}
	if e.Remember != nil {
		e.Remember(e.phone.UDID, e.root)
	}
	e.replan()
	_ = saveScanCache(e.root, e.phone.UDID, e.plan)
	e.phase = "ready"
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
	if e.plan == nil || e.busy() {
		e.mu.Unlock()
		return
	}
	began := time.Now()
	defer func() {
		s := e.State()
		log.Printf("export ended after %s, %s %s: complete %v, %d of %d arrived, %d only in iCloud, %d reduced, %d failed, %d other files failed, %d files left", time.Since(began).Round(time.Second), s.Phase, s.Error, s.Complete, s.Arrived, s.Total, s.Cloud, s.Reduced, s.Failed, s.Extras, s.Todo)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var order []int
	var need int64
	add := func(i int) {
		it := &e.plan.items[i]
		if it.state == arrived || it.size < 0 {
			return
		}
		it.state, it.why = waiting, ""
		order = append(order, i)
		need += it.size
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
	free := win.Free(root)
	if free >= 0 && free < need+200<<20 {
		e.err, e.phase = "space", "ready"
		e.mu.Unlock()
		return
	}
	e.cancel, e.phase, e.err, e.pause, e.speed, e.instSpeed, e.peakSpeed, e.changed, e.report = cancel, "copying", "", "", 0, 0, 0, 0, ""
	e.lastCell.Store(-1)
	e.mu.Unlock()

	if e.Remember != nil {
		e.Remember(e.phone.UDID, root)
	}
	awake := win.KeepAwake()
	defer awake()
	stopMeter := e.meter()
	queue := make(chan int)
	errs := make(chan error, e.Workers)
	for w := 0; w < e.Workers; w++ {
		go func() {
			err := e.worker(ctx, root, queue)
			if err != nil {
				cancel()
			}
			errs <- err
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
	var failure error
	for w := 0; w < e.Workers; w++ {
		if err := <-errs; err != nil && (failure == nil || errors.Is(failure, errStopped)) {
			failure = err
		}
	}
	stopMeter()
	if failure == nil && stopped {
		failure = errStopped // both workers happened to be between two files
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel, e.pause = nil, ""
	var local localError
	switch {
	case errors.As(failure, &local):
		e.phase, e.err = "ready", "disk"
		log.Print("this computer: ", failure)
		if win.IsDiskFull(failure) {
			e.err = "space"
		}
	case failure != nil:
		e.phase = "ready"
	default:
		e.phase = "done"
		if path, err := e.writeReport(lang); err == nil {
			e.report = path
		}
	}
}

// Check reads every copy on this computer again and compares it with what the phone sent.
func (e *Engine) Check(lang string) {
	e.mu.Lock()
	if e.plan == nil || e.busy() {
		e.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var list []int
	for i := range e.plan.items {
		if e.plan.items[i].state == arrived {
			list = append(list, i)
		}
	}
	before, root := e.phase, e.root
	e.cancel, e.phase, e.found, e.changed = cancel, "checking", 0, 0
	e.mu.Unlock()
	awake := win.KeepAwake()
	defer awake()
	bad := 0
	for _, i := range list {
		it := &e.plan.items[i]
		sum, err := hashFile(ctx, filepath.Join(root, filepath.FromSlash(it.rel)), nil)
		if errors.Is(err, errStopped) {
			break
		}
		e.mu.Lock()
		if e.found++; err != nil || sum != it.hash {
			bad++
			e.changed = bad
			// Bring it again under a new name; the damaged file is left alone.
			it.state = waiting
			e.bytes.Add(-it.size)
			it.rel = freeName(root, it.rel)
		}
		e.mu.Unlock()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel, e.changed, e.phase = nil, bad, before
	if bad > 0 {
		e.phase, e.report = "ready", ""
	}
}

func freeName(root, rel string) string {
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); os.IsNotExist(err) {
		return rel
	}
	ext := filepath.Ext(rel)
	for n := 2; ; n++ {
		name := strings.TrimSuffix(rel, ext) + " (" + itoa(n) + ")" + ext
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); os.IsNotExist(err) {
			return name
		}
	}
}

func (e *Engine) meter() func() {
	quit := make(chan struct{})
	go func() {
		last, at := e.bytes.Load(), time.Now()
		for {
			select {
			case <-quit:
				return
			case <-time.After(500 * time.Millisecond):
			}
			now, bytes := time.Now(), e.bytes.Load()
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
			if e.speed > e.peakSpeed {
				e.peakSpeed = e.speed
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
	s := State{Phase: e.phase, Found: e.found, ScanStage: e.scanStage, ScanDone: e.scanDone, ScanTotal: e.scanTotal, ScanBytes: e.scanBytes, Error: e.err, Pause: e.pause, Changed: e.changed, Report: e.report != "", Bytes: max(e.bytes.Load(), 0), PerCell: 1, ActiveCell: -1, Years: []Year{}}
	if e.phone != nil {
		s.Phone = e.phone.Name
	}
	if e.plan == nil {
		return s
	}
	p := e.plan
	s.Known, s.Shared, s.Sent, s.Dest, s.Total = p.known, p.shared, p.sent, e.root, len(p.photos)
	if time.Since(e.freeAt) > 3*time.Second {
		e.free, e.freeAt = win.Free(e.root), time.Now()
	}
	s.Free, s.OneDrive = e.free, strings.Contains(strings.ToLower(e.root), "onedrive")
	for i := range p.items {
		it := &p.items[i]
		s.Need += max(it.size, 0)
		if it.state == arrived {
			s.Files++
		} else if it.size >= 0 {
			s.Todo++
		}
		if it.owner < 0 {
			s.Loose++
			if it.state == failed {
				s.Extras++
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
	if e.phase == "copying" {
		for i := range p.items {
			if it := &p.items[i]; it.state == waiting && it.size >= 0 {
				s.Tail++
				s.Rest += it.size
			}
		}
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
			active := Now{Name: it.base, Size: it.size, Got: got, Back: min(f.back.Load(), it.size), Check: f.check.Load(), Loose: it.owner < 0, Stalled: stalled, Retry: f.retry, Cell: cellIdx}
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
			s.Left = int(float64(s.Rest) / e.speed)
		}
	}
	// The one sentence this app exists for. Every entry of the album is on this
	// computer, original size, checked, and nothing else on the phone failed.
	// A stale cache (phone DB changed since saving) never claims complete until recounted.
	s.Cached, s.Stale = p.cached, p.stale
	if !e.cachedAt.IsZero() {
		s.CachedAt = e.cachedAt.Unix()
	}
	s.Complete = p.known && !p.stale && s.Total > 0 && s.Arrived == s.Total && s.Extras == 0 && e.settled()
	return s
}

// settled reports whether no file, listed or not, is still outstanding.
func (e *Engine) settled() bool {
	for i := range e.plan.items {
		if e.plan.items[i].state != arrived {
			return false
		}
	}
	return true
}
