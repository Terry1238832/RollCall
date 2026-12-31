package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rollcall/internal/library"
	"rollcall/internal/mock"
)

func day(d int) time.Time { return time.Date(2026, 5, d, 9, 0, 0, 0, time.Local) }

type rig struct {
	*testing.T
	phone *mock.Phone
	rows  []mock.Row
	root  string
	cache string
}

func newRig(t *testing.T) *rig {
	p, err := mock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	t.Setenv("USBMUXD_SOCKET_ADDRESS", p.Address())
	return &rig{T: t, phone: p, root: t.TempDir(), cache: t.TempDir()}
}

// album adds an album entry whose original is on the phone.
func (r *rig) album(dir, file string, size int64, taken time.Time) {
	r.phone.Add(dir+"/"+file, mock.File{Size: size, Mod: taken})
	r.entry(dir, file, size, taken)
}

func (r *rig) entry(dir, file string, size int64, taken time.Time) {
	r.rows = append(r.rows, mock.Row{Asset: library.Asset{Dir: dir, File: file, OriginalName: file, OriginalSize: size, Taken: taken, Video: strings.HasSuffix(file, ".MP4")}})
}

func (r *rig) save() {
	if err := r.phone.SetLibrary(r.rows); err != nil {
		r.Fatal(err)
	}
}

func (r *rig) start() *Engine {
	r.Helper()
	e := New(r.root)
	e.Poll, e.Timeout, e.Cache = 20*time.Millisecond, 5*time.Second, r.cache
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	e.Run(ctx)
	if s := e.State(); s.Phase != "ready" {
		r.Fatalf("phase %q", s.Phase)
	}
	return e
}

func (r *rig) copied(e *Engine) State {
	r.Helper()
	e.Copy("zh")
	return e.State()
}

func (r *rig) files() map[string]int64 {
	out := map[string]int64{}
	filepath.Walk(r.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.Contains(p, ".rollcall") && filepath.Ext(p) != ".txt" {
			rel, _ := filepath.Rel(filepath.Join(r.root, "小林的 iPhone"), p)
			out[filepath.ToSlash(rel)] = info.Size()
		}
		return nil
	})
	return out
}

func (r *rig) want(s State, total, arrived, cloud, reduced, failed int, complete bool) {
	r.Helper()
	got := fmt.Sprint(s.Total, s.Arrived, s.Cloud, s.Reduced, s.Failed, s.Complete)
	if want := fmt.Sprint(total, arrived, cloud, reduced, failed, complete); got != want {
		r.Fatalf("total arrived cloud reduced failed complete = %s, want %s", got, want)
	}
}

func TestEverythingArrives(t *testing.T) {
	r := newRig(t)
	r.phone.TrustAfter = 3
	r.album("DCIM/100APPLE", "IMG_0001.HEIC", 2_500_000, day(1))
	r.phone.Add("DCIM/100APPLE/IMG_0001.MOV", mock.File{Size: 1_200_000}) // live photo clip
	r.phone.Add("DCIM/100APPLE/IMG_0001.AAE", mock.File{Size: 800})
	r.phone.Add("PhotoData/Mutations/DCIM/100APPLE/IMG_0001/Adjustments/FullSizeRender.heic", mock.File{Size: 900_000})
	r.phone.Add("PhotoData/Mutations/DCIM/100APPLE/IMG_0001/Adjustments/Adjustments.plist", mock.File{Size: 100})
	r.album("DCIM/101APPLE", "IMG_0001.HEIC", 1_000_000, day(2)) // same name, same month
	r.album("DCIM/101APPLE", "IMG_0002.MP4", 5_000_000, day(3))
	r.entry("PhotoData/CPLAssets/group7", "0F3A.HEIC", 700_000, day(4)) // came down from iCloud
	r.rows[len(r.rows)-1].OriginalName = "IMG_7788.HEIC"
	r.rows[len(r.rows)-1].Hidden = true
	r.rows[len(r.rows)-2].Burst = true
	r.phone.Add("PhotoData/CPLAssets/group7/0F3A.HEIC", mock.File{Size: 700_000})
	r.phone.Add("DCIM/100APPLE/IMG_0900.HEIC", mock.File{Size: 5000}) // recently deleted
	r.rows = append(r.rows, mock.Row{Trashed: true, Asset: library.Asset{Dir: "DCIM/100APPLE", File: "IMG_0900.HEIC", Taken: day(1)}})
	r.rows = append(r.rows, mock.Row{Shared: true, Asset: library.Asset{Dir: "PhotoData/PhotoCloudSharingData/1", File: "S.JPG", Taken: day(1)}})
	r.rows = append(r.rows, mock.Row{Sent: true, Asset: library.Asset{Dir: "1", File: "M.JPG", Taken: day(1)}})
	r.save()

	e := r.start()
	r.want(e.State(), 4, 0, 0, 0, 0, false)
	s := r.copied(e)
	r.want(s, 4, 4, 0, 0, 0, true)
	if s.Shared != 1 || s.Sent != 1 || s.Hidden != 1 || s.Bursts != 1 || s.Videos != 1 || s.Phase != "done" {
		t.Fatalf("%+v", s)
	}
	if text, _ := os.ReadFile(e.ReportFile()); !strings.Contains(string(text), languages["zh"].sent+": 1") {
		t.Fatalf("report: %s", text)
	}
	want := map[string]int64{"2026/2026-05/IMG_0001.HEIC": 1_000_000, "2026/2026-05/IMG_0001 (2).HEIC": 2_500_000, "2026/2026-05/IMG_0001 (2).MOV": 1_200_000,
		"2026/2026-05/IMG_0001 (2).AAE": 800, "2026/2026-05/IMG_0001_edited (2).heic": 900_000, "2026/2026-05/IMG_0002.MP4": 5_000_000, "2026/2026-05/IMG_7788.HEIC": 700_000}
	alt := map[string]int64{"2026/2026-05/IMG_0001.HEIC": 2_500_000, "2026/2026-05/IMG_0001.MOV": 1_200_000, "2026/2026-05/IMG_0001.AAE": 800, "2026/2026-05/IMG_0001_edited.heic": 900_000,
		"2026/2026-05/IMG_0001 (2).HEIC": 1_000_000, "2026/2026-05/IMG_0002.MP4": 5_000_000, "2026/2026-05/IMG_7788.HEIC": 700_000}
	if got := fmt.Sprint(r.files()); got != fmt.Sprint(want) && got != fmt.Sprint(alt) {
		t.Fatalf("files: %s", got)
	}
	for _, it := range e.plan.items {
		data, _ := os.ReadFile(filepath.Join(e.root, it.rel))
		if !bytes.Equal(data, mock.Content(it.phone, it.size)) {
			t.Fatalf("%s differs from the phone", it.rel)
		}
	}
	info, _ := os.Stat(filepath.Join(e.root, "2026/2026-05/IMG_0002.MP4"))
	if !info.ModTime().Equal(day(3)) {
		t.Fatalf("date %v", info.ModTime())
	}

	// A second run copies nothing again.
	before := len(r.phone.Opened)
	opened := fmt.Sprint(r.phone.Opened["DCIM/101APPLE/IMG_0002.MP4"])
	e = r.start()
	r.want(e.State(), 4, 4, 0, 0, 0, true)
	r.want(r.copied(e), 4, 4, 0, 0, 0, true)
	if len(r.phone.Opened) != before || opened != fmt.Sprint(r.phone.Opened["DCIM/101APPLE/IMG_0002.MP4"]) {
		t.Fatal("copied again")
	}
}

func TestNeverSaysCompleteWhenSomethingIsOnlyInICloud(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.HEIC", 1000, day(1))
	r.entry("DCIM/100APPLE", "IMG_0002.HEIC", 3_000_000, day(2)) // listed, not on the phone
	r.album("DCIM/100APPLE", "IMG_0003.HEIC", 400_000, day(3))
	r.rows[len(r.rows)-1].OriginalSize = 3_000_000 // the phone kept a smaller copy
	r.save()
	e := r.start()
	s := r.copied(e)
	r.want(s, 3, 1, 1, 1, 0, false)
	report, _ := os.ReadFile(e.ReportFile())
	for _, want := range []string{"还没到齐", "IMG_0002.HEIC  只在 iCloud", "IMG_0003.HEIC  只有缩小版"} {
		if !strings.Contains(string(report), want) {
			t.Fatalf("report lacks %q:\n%s", want, report)
		}
	}
}

func TestShortDownloadFolder(t *testing.T) {
	r := newRig(t)
	r.phone.Add("PhotoData/CPLAssets/group1/A.HEIC", mock.File{Size: 1000})
	r.entry("CPLAssets/group1", "A.HEIC", 1000, day(1))
	r.save()
	r.want(r.copied(r.start()), 1, 1, 0, 0, 0, true)
}

func TestUnknownAlbumIsNeverComplete(t *testing.T) {
	r := newRig(t)
	r.phone.Add("DCIM/100APPLE/IMG_0001.HEIC", mock.File{Size: 1000})
	r.phone.Add("PhotoData/Photos.sqlite", mock.File{Data: []byte("not a database")})
	s := r.copied(r.start())
	r.want(s, 1, 1, 0, 0, 0, false)
	if s.Known {
		t.Fatal("album should be unknown")
	}
}

func many(r *rig, n int) {
	for i := 0; i < n; i++ {
		r.album("DCIM/100APPLE", fmt.Sprintf("IMG_%04d.HEIC", i), 300_000, day(1+i%28))
	}
	r.save()
}

func TestCableOutAndBack(t *testing.T) {
	r := newRig(t)
	many(r, 60)
	e := r.start()
	r.phone.CutAfter = 8_000_000
	paused := make(chan string, 1)
	go func() {
		for i := 0; i < 500; i++ {
			if s := e.State(); s.Pause != "" {
				paused <- s.Pause
				time.Sleep(300 * time.Millisecond)
				r.phone.Plug()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		paused <- ""
		r.phone.Plug()
	}()
	r.want(r.copied(e), 60, 60, 0, 0, 0, true)
	if why := <-paused; why != "unplugged" {
		t.Fatalf("pause %q", why)
	}
	if n := len(r.files()); n != 60 {
		t.Fatalf("%d files", n)
	}
}

func TestStalledPhone(t *testing.T) {
	r := newRig(t)
	many(r, 20)
	e := r.start()
	e.Timeout = 300 * time.Millisecond
	r.phone.StallAfter = 2_000_000
	r.want(r.copied(e), 20, 20, 0, 0, 0, true)
}

func TestOneBadFileDoesNotStopTheRest(t *testing.T) {
	r := newRig(t)
	many(r, 10)
	r.phone.Add("DCIM/100APPLE/IMG_0003.HEIC", mock.File{Size: 300_000, Error: true, Mod: day(4)})
	r.phone.Add("DCIM/100APPLE/IMG_0004.HEIC", mock.File{Size: 300_000, Short: 10, Mod: day(5)})
	e := r.start()
	r.want(r.copied(e), 10, 8, 0, 0, 2, false)
	for f := range r.files() {
		if strings.HasSuffix(f, ".part") {
			t.Fatalf("left behind %s", f)
		}
	}
	r.phone.Add("DCIM/100APPLE/IMG_0003.HEIC", mock.File{Size: 300_000, Mod: day(4)})
	r.phone.Add("DCIM/100APPLE/IMG_0004.HEIC", mock.File{Size: 300_000, Mod: day(5)})
	r.want(r.copied(e), 10, 10, 0, 0, 0, true)
}

func TestLostNotesDoNotMakeDuplicates(t *testing.T) {
	r := newRig(t)
	many(r, 12)
	e := r.start()
	r.copied(e)
	os.RemoveAll(filepath.Join(e.root, ".rollcall"))
	e = r.start()
	r.want(e.State(), 12, 0, 0, 0, 0, false) // not trusted until compared again
	r.want(r.copied(e), 12, 12, 0, 0, 0, true)
	if n := len(r.files()); n != 12 {
		t.Fatalf("%d files", n)
	}
}

func TestNeverOverwritesAStranger(t *testing.T) {
	r := newRig(t)
	many(r, 1)
	mine := filepath.Join(r.root, "小林的 iPhone", "2026", "2026-05", "IMG_0000.HEIC")
	os.MkdirAll(filepath.Dir(mine), 0o755)
	os.WriteFile(mine, bytes.Repeat([]byte("x"), 300_000), 0o644) // same name and size, other content
	e := r.start()
	r.want(r.copied(e), 1, 1, 0, 0, 0, true)
	if data, _ := os.ReadFile(mine); data[0] != 'x' || len(r.files()) != 2 {
		t.Fatal("overwritten")
	}
	r.want(r.start().State(), 1, 1, 0, 0, 0, true)
}

func TestCheckFindsADamagedCopy(t *testing.T) {
	r := newRig(t)
	many(r, 5)
	e := r.start()
	r.copied(e)
	e.Check("zh")
	r.want(e.State(), 5, 5, 0, 0, 0, true)
	bad := filepath.Join(e.root, filepath.FromSlash(e.plan.items[2].rel))
	data, _ := os.ReadFile(bad)
	data[1000] ^= 1
	os.WriteFile(bad, data, 0o644)
	e.Check("zh")
	s := e.State()
	r.want(s, 5, 4, 0, 0, 0, false)
	if s.Changed != 1 || s.Phase != "ready" {
		t.Fatalf("%+v", s)
	}
	r.want(r.copied(e), 5, 5, 0, 0, 0, true)
	r.want(r.start().State(), 5, 5, 0, 0, 0, true)
}

func TestDeletedCopyIsNoticed(t *testing.T) {
	r := newRig(t)
	many(r, 5)
	e := r.start()
	r.copied(e)
	os.Remove(filepath.Join(e.root, filepath.FromSlash(e.plan.items[1].rel)))
	r.want(r.start().State(), 5, 4, 0, 0, 0, false)
}

func TestStopAndGoOn(t *testing.T) {
	r := newRig(t)
	many(r, 40)
	r.phone.BytesPerSec = 20_000_000
	e := r.start()
	go func() {
		for i := 0; i < 2000 && e.State().Arrived == 0; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		e.Stop()
	}()
	s := r.copied(e)
	if s.Phase != "ready" || s.Complete || s.Arrived == 0 || s.Arrived == 40 {
		t.Fatalf("%+v", s)
	}
	r.phone.BytesPerSec = 0
	r.want(r.copied(e), 40, 40, 0, 0, 0, true)
}

func TestUnwritableFolder(t *testing.T) {
	r := newRig(t)
	many(r, 3)
	e := r.start()
	blocked := filepath.Join(r.root, "file")
	os.WriteFile(blocked, nil, 0o644)
	e.Choose(blocked)
	s := r.copied(e)
	if s.Error != "disk" || s.Complete {
		t.Fatalf("%+v", s)
	}
}

func TestBigAlbumFitsTheWall(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 27000; i++ {
		r.entry("DCIM/100APPLE", fmt.Sprintf("IMG_%05d.HEIC", i), 1, time.Date(2015+i/3000, 3, 1, 0, 0, i%60, 0, time.Local))
	}
	r.save()
	s := r.start().State()
	cells := 0
	for _, y := range s.Years {
		cells += len(y.Cells)
	}
	if s.Cloud != 27000 || len(s.Years) != 9 || s.PerCell != 2 || cells > maxCells {
		t.Fatalf("cloud %d years %d per %d cells %d", s.Cloud, len(s.Years), s.PerCell, cells)
	}
}

func TestSafeNames(t *testing.T) {
	for in, want := range map[string]string{"a:b?.JPG": "a_b_.JPG", "CON.JPG": "_CON.JPG", "小林的 iPhone. ": "小林的 iPhone", `..\x`: ".._x", "": "_"} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFolderIsRemembered(t *testing.T) {
	r := newRig(t)
	many(r, 3)
	kept := map[string]string{}
	open := func() *Engine {
		e := New(r.root)
		e.Poll = 20 * time.Millisecond
		e.Recall = func(id string) string { return kept[id] }
		e.Remember = func(id, dir string) { kept[id] = dir }
		e.Run(context.Background())
		return e
	}
	e := open()
	other := filepath.Join(r.root, "D")
	e.Choose(other)
	r.want(r.copied(e), 3, 3, 0, 0, 0, true)
	if want := filepath.Join(other, "小林的 iPhone"); e.Folder() != want {
		t.Fatalf("folder %s", e.Folder())
	}
	e = open()
	r.want(e.State(), 3, 3, 0, 0, 0, true)
	e.Choose(e.Folder()) // picking the same folder again must not nest another one in it
	r.want(e.State(), 3, 3, 0, 0, 0, true)
}

func TestAlbumTellsWhenPhotosWereTaken(t *testing.T) {
	r := newRig(t)
	add := func(n int, at time.Time, change func(*mock.Row)) {
		r.album("DCIM/100APPLE", fmt.Sprintf("IMG_%04d.HEIC", n), 10, at)
		if change != nil {
			change(&r.rows[len(r.rows)-1])
		}
	}
	tokyo := func(row *mock.Row) { row.Zone, row.Zoned = 9*3600, true }
	add(1, time.Date(2023, 6, 1, 15, 30, 0, 0, time.UTC), tokyo) // half past midnight on 2 June there
	add(2, time.Date(2023, 6, 3, 3, 0, 0, 0, time.UTC), tokyo)
	add(3, time.Date(2023, 6, 3, 4, 0, 0, 0, time.UTC), func(row *mock.Row) { tokyo(row); row.Favorite = true })
	add(4, time.Date(2024, 6, 20, 12, 0, 0, 0, time.Local), nil)
	add(5, time.Date(2015, 1, 1, 12, 0, 0, 0, time.Local), func(row *mock.Row) { row.Hidden = true })
	r.save()
	e := r.start()
	s, a := e.State(), e.Album(time.Date(2025, 6, 3, 9, 0, 0, 0, time.Local))
	if a.ID != s.Album || len(a.Years) != len(s.Years) {
		t.Fatalf("%+v %+v", a, s)
	}
	for i, y := range a.Years {
		if len(y.Times) != len(s.Years[i].Cells) || len(y.Kinds) != len(y.Times) {
			t.Fatalf("year %d: %+v and %+v", i, y, s.Years[i])
		}
	}
	day := func(y, m, d int) int64 { return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC).Unix() / 86400 }
	if a.First != day(2023, 6, 2)*1440+30 || a.Hours[0] != 1 || a.Night != 1 || a.Favorites != 1 || a.Days != 3 {
		t.Errorf("%+v", a)
	}
	if a.Busiest != (Day{day(2023, 6, 3), 2}) || a.Streak != (Streak{day(2023, 6, 2), 2}) {
		t.Errorf("busiest %+v streak %+v", a.Busiest, a.Streak)
	}
	if len(a.Today) != 1 || a.Today[0] != (YearDay{2023, day(2023, 6, 3), 2}) {
		t.Errorf("today %+v", a.Today)
	}
	if a.Years[1].Kinds != "200" {
		t.Errorf("kinds %q", a.Years[1].Kinds)
	}
}

// The photos are all here, a big file the album does not list is not: the
// window has to be able to say which file that is and how much is left.
func TestLastBigFileIsNamed(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0002.HEIC", 5000, day(1))
	r.phone.Add("DCIM/100APPLE/IMG_0001.MOV", mock.File{Size: 24 << 20, Mod: day(2)})
	r.phone.BytesPerSec = 24 << 20
	r.save()
	e := r.start()
	done := make(chan State)
	go func() { done <- r.copied(e) }()
	last, seen, checked := int64(1<<62), 0, false
	for {
		select {
		case s := <-done:
			if seen < 3 || !checked {
				t.Fatalf("saw the last file %d times, being checked: %v", seen, checked)
			}
			r.want(s, 1, 1, 0, 0, 0, true)
			if s.Tail != 0 || s.Rest != 0 || s.Now != nil {
				t.Fatalf("done, but %d files and %d bytes left, now %v", s.Tail, s.Rest, s.Now)
			}
			return
		case <-time.After(2 * time.Millisecond):
		}
		s := e.State()
		if s.Phase != "copying" || s.Arrived != 1 || s.Now == nil {
			continue
		}
		seen++
		checked = checked || s.Now.Check
		if s.Complete || s.Tail != 1 || s.Now.Name != "IMG_0001.MOV" || !s.Now.Loose || s.Now.Size != 24<<20 {
			t.Fatalf("complete %v, tail %d, now %+v", s.Complete, s.Tail, *s.Now)
		}
		if len(s.Active) != 1 || s.Active[0].Name != "IMG_0001.MOV" {
			t.Fatalf("active %+v", s.Active)
		}
		if s.Rest > last || s.Rest != s.Now.Size-s.Now.Got || (s.Now.Check && s.Rest != 0) {
			t.Fatalf("rest %d after %d, now %+v", s.Rest, last, *s.Now)
		}
		last = s.Rest
	}
}

func TestScanReportsStagesAndClearsWhenReady(t *testing.T) {
	r := newRig(t)
	many(r, 80)
	e := New(r.root)
	e.Poll, e.Timeout = 20*time.Millisecond, 5*time.Second
	r.phone.BytesPerSec = 512 << 10
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() {
		e.Run(ctx)
		close(done)
	}()
	stages := map[string]bool{}
	for {
		select {
		case <-done:
			s := e.State()
			if s.Phase != "ready" || s.Total != 80 || s.ScanStage != "" || s.ScanTotal != 0 {
				t.Fatalf("final state %+v", s)
			}
			if len(stages) == 0 {
				t.Fatal("expected to observe at least one scan stage")
			}
			return
		case <-time.After(1 * time.Millisecond):
			if s := e.State(); s.Phase == "reading" && s.ScanStage != "" {
				stages[s.ScanStage] = true
			}
		}
	}
}

// fewIsMany makes a handful of files count as a lot left to copy.
func fewIsMany(t *testing.T) {
	was := manyLeft
	manyLeft = 3
	t.Cleanup(func() { manyLeft = was })
}

func TestGoesOnWithTheLastCount(t *testing.T) {
	r := newRig(t)
	many(r, 6)
	if s := r.start().State(); s.Cached || s.Total != 6 {
		t.Fatalf("first run should not be cached: %+v", s)
	}
	read := func() int { return r.phone.Opened["PhotoData/Photos.sqlite"] }
	before := read()
	if s := r.start().State(); !s.Cached || s.Stale || s.Total != 6 || read() != before {
		t.Fatalf("the album did not change, no need to read it: %+v", s)
	}

	// The album changed and little is left: it is simply counted again.
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	if s := r.start().State(); s.Cached || s.Stale || s.Total != 7 {
		t.Fatalf("should have counted again: %+v", s)
	}
}

func TestExportFromAnOldCountEndsWithANewOne(t *testing.T) {
	fewIsMany(t)
	r := newRig(t)
	many(r, 6)
	r.start()
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	e := r.start()
	if s := e.State(); !s.Cached || !s.Stale || s.Total != 6 || s.Complete {
		t.Fatalf("should go on at once: %+v", s)
	}
	s := r.copied(e) // brings the six, counts, and brings the seventh
	r.want(s, 7, 7, 0, 0, 0, true)
	if s.Stale || s.Again || s.Phase != "done" {
		t.Fatalf("%+v", s)
	}
}

func TestOldCountNeverSaysComplete(t *testing.T) {
	fewIsMany(t)
	r := newRig(t)
	many(r, 6)
	r.start()
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	e := r.start()
	r.phone.LeaveOn = "PhotoData/Photos.sqlite" // gone when it is to be counted again
	s := r.copied(e)
	if s.Complete || !s.Stale || s.Total != 6 || s.Arrived != 6 || s.Phase != "done" {
		t.Fatalf("%+v", s)
	}
	if text, _ := os.ReadFile(e.ReportFile()); strings.Contains(string(text), "全部到齐：") || !strings.Contains(string(text), "上次点到的 6 张") {
		t.Fatalf("report: %s", text)
	}
}

func TestAlbumThatChangesWhileItIsReadProvesNothing(t *testing.T) {
	r := newRig(t)
	many(r, 4)
	r.phone.Restless = 1 << 30
	s := r.copied(r.start())
	r.want(s, 4, 4, 0, 0, 0, false)
	if !s.Stale {
		t.Fatalf("%+v", s)
	}
	r.phone.Restless = 1 // once is no problem: it is read again
	r.want(r.start().State(), 4, 4, 0, 0, 0, true)
}

// A phone on a charger looks through its photos and writes to the database all
// the time. That alone is no reason to doubt the count.
func TestBusyPhoneIsNotANewAlbum(t *testing.T) {
	for _, journal := range []bool{false, true} {
		r := newRig(t)
		r.phone.Journal = journal
		many(r, 300)
		e := r.start()
		r.want(e.State(), 300, 0, 0, 0, 0, false)
		r.save() // the same photos in a file that changed
		asked := r.phone.Asked
		s := r.copied(e)
		r.want(s, 300, 300, 0, 0, 0, true)
		if n := r.phone.Asked - asked; s.Stale || n > 350 { // once per photo while copying, and the database
			t.Fatalf("counted again, %d questions: %+v", n, s)
		}
		r.save()
		s = r.start().State()
		r.want(s, 300, 300, 0, 0, 0, true)
		if !s.Cached || s.Stale {
			t.Fatalf("the album is the same: %+v", s)
		}
		r.rows[7].Trashed = true // and now it is not
		r.save()
		if s = r.start().State(); s.Cached || s.Total != 299 {
			t.Fatalf("%+v", s)
		}
	}
}

// Someone pulls the cable while the window has its last look at the album.
func TestUnpluggedDuringTheLastLook(t *testing.T) {
	r := newRig(t)
	many(r, 200)
	e := r.start()
	r.save()
	r.phone.LeaveOn = "PhotoData/Photos.sqlite"
	began := time.Now()
	s := r.copied(e)
	if took := time.Since(began); took > 12*time.Second {
		t.Fatalf("it took %v to give up", took)
	}
	if s.Phase != "done" || s.Complete || !s.Stale || s.Arrived != 200 {
		t.Fatalf("%+v", s)
	}
}

func TestSecondCountOnlyAsksAboutWhatIsNew(t *testing.T) {
	r := newRig(t)
	many(r, 80)
	r.copied(r.start())
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	before := r.phone.Asked
	r.want(r.start().State(), 81, 80, 0, 0, 0, false)
	if n := r.phone.Asked - before; n > 20 {
		t.Fatalf("asked about %d files", n)
	}
}

// After a reset the phone starts again at IMG_0001. The new photos must not
// pass for the old ones just because they have the same names.
func TestSameNamesAfterAReset(t *testing.T) {
	r := newRig(t)
	many(r, 12)
	r.phone.Add("DCIM/100APPLE/IMG_0001.MOV", mock.File{Size: 90_000, Mod: day(2)})
	r.want(r.copied(r.start()), 12, 12, 0, 0, 0, true)
	r.rows = nil
	for i := 0; i < 12; i++ {
		r.album("DCIM/100APPLE", fmt.Sprintf("IMG_%04d.HEIC", i), 200_000, day(1+i).AddDate(0, 1, 0))
	}
	r.phone.Add("DCIM/100APPLE/IMG_0001.MOV", mock.File{Size: 90_000, Mod: day(2).AddDate(0, 1, 0)})
	r.save()
	e := r.start()
	r.want(e.State(), 12, 0, 0, 0, 0, false)
	r.want(r.copied(e), 12, 12, 0, 0, 0, true)
	if n := len(r.files()); n != 26 {
		t.Fatalf("%d files, want the 13 old and the 13 new ones", n)
	}
}

func TestCountGoesOnAfterAHiccup(t *testing.T) {
	r := newRig(t)
	many(r, 120)
	r.phone.CutStats = 60
	r.want(r.start().State(), 120, 0, 0, 0, 0, false)
	if n := r.phone.Opened["PhotoData/Photos.sqlite"]; n != 1 {
		t.Fatalf("the count started over: the album was read %d times", n)
	}
}

func TestCountingCreatesNothing(t *testing.T) {
	r := newRig(t)
	many(r, 3)
	r.start()
	if left, _ := os.ReadDir(r.root); len(left) != 0 {
		t.Fatalf("created %v before anything was copied", left)
	}
}

// plugBack puts the cable back whenever it is out, until the test ends.
func (r *rig) plugBack(e *Engine) {
	quit := make(chan struct{})
	r.Cleanup(func() { close(quit) })
	go func() {
		for {
			select {
			case <-quit:
				return
			case <-time.After(10 * time.Millisecond):
			}
			if e.State().Pause != "" {
				r.phone.Plug()
			}
		}
	}()
}

func (r *rig) sameAsPhone(e *Engine) {
	r.Helper()
	for _, it := range e.plan.items {
		data, _ := os.ReadFile(filepath.Join(e.root, it.rel))
		if !bytes.Equal(data, mock.Content(it.phone, it.size)) {
			r.Fatalf("%s differs from the phone", it.rel)
		}
	}
	for f := range r.files() {
		if strings.HasSuffix(f, ".part") {
			r.Fatalf("left behind %s", f)
		}
	}
}

// The cable drops more often than one file may fail, each time a bit further on.
func TestLongVideoGoesOnWhereItStopped(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.MP4", 40<<20+123, day(1))
	r.save()
	e := r.start()
	r.phone.Drops = 4 << 20
	r.plugBack(e)
	r.want(r.copied(e), 1, 1, 0, 0, 0, true)
	r.sameAsPhone(e)
	if s := e.State(); s.Bytes != s.Need {
		t.Fatalf("%d of %d bytes", s.Bytes, s.Need)
	}
}

func TestPhoneThatCannotGoOnInTheMiddle(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.MP4", 6<<20+5, day(1))
	r.save()
	e := r.start()
	r.phone.NoSeek, r.phone.CutAfter = true, 3<<20
	r.plugBack(e)
	r.want(r.copied(e), 1, 1, 0, 0, 0, true)
	r.sameAsPhone(e)
}

// The connection breaks at the same photo more often than one file may fail.
func TestUnluckyPhotoGetsAnotherChance(t *testing.T) {
	r := newRig(t)
	many(r, 6)
	r.phone.Shaky = map[string]int{"DCIM/100APPLE/IMG_0002.HEIC": 8}
	r.want(r.copied(r.start()), 6, 6, 0, 0, 0, true)

	r = newRig(t)
	many(r, 6)
	r.phone.Shaky = map[string]int{"DCIM/100APPLE/IMG_0002.HEIC": 1 << 30}
	r.want(r.copied(r.start()), 6, 5, 0, 0, 1, false)
}

// The video changed while the cable was out: the two halves must not be joined.
func TestVideoChangedWhileUnplugged(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.MP4", 6<<20, day(1))
	r.save()
	e := r.start()
	r.phone.CutAfter = 3 << 20
	go func() {
		for s := e.State(); s.Pause == "" || s.Bytes == 0; s = e.State() {
			time.Sleep(time.Millisecond)
		}
		r.phone.Add("DCIM/100APPLE/IMG_0001.MP4", mock.File{Data: bytes.Repeat([]byte("new"), 3<<20), Mod: day(3)})
		r.plugBack(e)
	}()
	s := r.copied(e)
	if s.Arrived != 1 || s.Bytes != 9<<20 {
		t.Fatalf("%+v", s)
	}
	data, _ := os.ReadFile(filepath.Join(e.root, e.plan.items[0].rel))
	if !bytes.Equal(data, bytes.Repeat([]byte("new"), 3<<20)) {
		t.Fatal("not the new video")
	}
	// The next run knows the new size and does not bring it a third time.
	e = r.start()
	r.copied(e)
	if n := len(r.files()); n != 1 {
		t.Fatalf("%d files", n)
	}
}

func TestShrunkOriginalIsNotComplete(t *testing.T) {
	r := newRig(t)
	many(r, 2)
	e := r.start()
	r.phone.Add("DCIM/100APPLE/IMG_0001.HEIC", mock.File{Size: 40_000, Mod: day(9)}) // after the count
	r.want(r.copied(e), 2, 1, 0, 1, 0, false)
}

func TestFilesTheDriveCannotHold(t *testing.T) {
	r := newRig(t)
	many(r, 3)
	r.album("DCIM/100APPLE", "IMG_0100.MP4", 5<<30, day(9))
	r.save()
	was := driveOf
	driveOf = func(string) (int64, int64) { return 32 << 10, 1<<32 - 1 } // as on a FAT32 drive
	defer func() { driveOf = was }()
	e := r.start()
	if s := e.State(); s.TooBig != 1 || s.Todo != 3 || s.Need != 900_000 {
		t.Fatalf("%+v", s)
	}
	s := r.copied(e)
	r.want(s, 4, 3, 0, 0, 1, false)
	if s.Phase != "done" || s.Todo != 0 || s.Bytes != s.Need {
		t.Fatalf("%+v", s)
	}
	if text, _ := os.ReadFile(e.ReportFile()); !strings.Contains(string(text), "IMG_0100.MP4  超过 4 GB") {
		t.Fatalf("report: %s", text)
	}
}

func TestCheckWithTheDriveGone(t *testing.T) {
	r := newRig(t)
	many(r, 5)
	e := r.start()
	r.copied(e)
	os.Rename(e.root, e.root+" away")
	e.Check("zh")
	s := e.State()
	r.want(s, 5, 5, 0, 0, 0, false) // nobody can say so without the drive
	if s.Error != "away" || s.Changed != 0 || s.Phase != "done" {
		t.Fatalf("%+v", s)
	}
	os.Rename(e.root+" away", e.root)
	e.Check("zh")
	if s := e.State(); s.Error != "" || s.Changed != 0 || s.Found != 5 {
		t.Fatalf("%+v", s)
	}
}

// Thousands of saved pictures can all be called "image.jpg".
func TestManyPhotosWithOneName(t *testing.T) {
	r := newRig(t)
	const n = 30_000
	p := &plan{known: true}
	for i := 0; i < n; i++ {
		file := fmt.Sprintf("%05d.JPG", i)
		p.items = append(p.items, item{phone: "PhotoData/CPLAssets/group1/" + file, size: 10, mod: day(1), owner: i, base: "image.jpg"})
		p.photos = append(p.photos, photo{Asset: library.Asset{Dir: "PhotoData/CPLAssets/group1", File: file, Taken: day(1)}, files: []int{i}})
	}
	began := time.Now()
	p.place(r.root, openManifest(r.root, "x"), 0, nil)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
	seen := map[string]bool{}
	for _, it := range p.items {
		seen[strings.ToLower(it.rel)] = true
	}
	if len(seen) != n {
		t.Fatalf("%d places for %d photos", len(seen), n)
	}
}

// Above maxCells a square stands for several photos. Everything the window
// lights up must still find its squares.
func TestSquaresThatStandForSeveralPhotos(t *testing.T) {
	p := &plan{known: true}
	const n = maxCells*2 + 10
	for i := 0; i < n; i++ {
		p.photos = append(p.photos, photo{Asset: library.Asset{Taken: time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local).Add(-time.Duration(i) * time.Hour)}})
	}
	p.photos[4].Favorite = true
	p.photos[n-1].Taken = time.Time{}
	p.lay()
	e := New(t.TempDir())
	e.plan = p
	a := e.Album(time.Now())
	if p.perCell != 3 {
		t.Fatalf("%d per square", p.perCell)
	}
	y := a.Years[0]
	if len(y.Ends) != len(y.Times) || len(y.Hours) != len(y.Times) || y.Kinds[:3] != "020" {
		t.Fatalf("%d %d %d %s", len(y.Times), len(y.Ends), len(y.Hours), y.Kinds[:3])
	}
	last, _ := p.photos[0].clock()
	if y.Times[0] != last || y.Ends[0] != last-120 || y.Hours[0] != 1<<0|1<<23|1<<22 {
		t.Fatalf("latest %d earliest %d hours %b", y.Times[0], y.Ends[0], y.Hours[0])
	}
	found := false
	for _, y := range a.Years {
		for i := range y.Ends {
			found = found || y.Kinds[i]&4 == 0 && y.Ends[i] == a.First
		}
	}
	if !found {
		t.Fatal("no square has the oldest photo")
	}
}

func TestCorruptScanCacheFallsBackSafely(t *testing.T) {
	r := newRig(t)
	many(r, 4)
	e := r.start()
	path := scanCachePath(r.cache, e.phone.UDID)
	// Write corrupt garbage to .scan.gz; next start must cleanly rescan without panicking.
	if err := os.WriteFile(path, []byte("not-gzip-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2 := r.start()
	if s := e2.State(); s.Cached || s.Total != 4 {
		t.Fatalf("expected clean fallback scan, got %+v", s)
	}
}

func TestNewEditIsNoticed(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.HEIC", 200_000, day(1))
	r.phone.Add("DCIM/100APPLE/IMG_0001.AAE", mock.File{Size: 600, Mod: day(1)})
	r.phone.Add("PhotoData/Mutations/DCIM/100APPLE/IMG_0001/Adjustments/FullSizeRender.heic", mock.File{Size: 150_000, Mod: day(1)})
	r.save()

	e := r.start()
	r.want(r.copied(e), 1, 1, 0, 0, 0, true)

	// The phone writes a new edit over the old one.
	r.phone.Add("DCIM/100APPLE/IMG_0001.AAE", mock.File{Size: 950, Mod: day(2)})
	r.phone.Add("PhotoData/Mutations/DCIM/100APPLE/IMG_0001/Adjustments/FullSizeRender.heic", mock.File{Size: 185_000, Mod: day(2)})
	r.rows[0].Edited = day(2)
	r.save()

	e2 := r.start()
	if s := e2.State(); s.Todo != 2 || s.Complete {
		t.Fatalf("expected re-edited sidecar & render to be re-statted and queued, got %+v", s)
	}
	r.want(r.copied(e2), 1, 1, 0, 0, 0, true)
}

func (r *rig) report(e *Engine) string {
	r.Helper()
	text, err := os.ReadFile(e.ReportFile())
	if err != nil {
		r.Fatal(err)
	}
	return string(text)
}

// The album never stands still and one photo cannot be read. After the last
// try the report must not claim more than the window does.
func TestReportNamesWhatIsStillWaiting(t *testing.T) {
	for _, restless := range []int{6, 1 << 30} {
		fewIsMany(t)
		r := newRig(t)
		many(r, 6)
		r.phone.Add("DCIM/100APPLE/IMG_0003.HEIC", mock.File{Size: 300_000, Error: true, Mod: day(4)})
		r.start()
		r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
		r.save()
		e := r.start()
		r.phone.Restless = restless
		s := r.copied(e)
		text := r.report(e)
		if s.Complete || s.Phase != "done" || strings.Contains(text, "全部到齐：") || strings.Contains(text, "张都到了") || !strings.Contains(text, "IMG_0003.HEIC") {
			t.Fatalf("%+v\n%s", s, text)
		}
	}
}

func TestPhotoTakenDuringTheExport(t *testing.T) {
	r := newRig(t)
	many(r, 6)
	e := r.start()
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	r.want(r.copied(e), 7, 7, 0, 0, 0, true)

	// This time the phone is gone when it should be counted again.
	r.album("DCIM/100APPLE", "IMG_0100.HEIC", 300_000, day(16))
	r.phone.LeaveOn = "PhotoData/Photos.sqlite"
	r.save()
	s := r.copied(e)
	if text := r.report(e); s.Complete || !s.Stale || s.Phase != "done" || strings.Contains(text, "全部到齐：") {
		t.Fatalf("%+v\n%s", s, text)
	}
}

func TestDamageIsRemembered(t *testing.T) {
	r := newRig(t)
	many(r, 5)
	e := r.start()
	r.copied(e)
	bad := filepath.Join(e.root, filepath.FromSlash(e.plan.items[2].rel))
	data, _ := os.ReadFile(bad)
	data[1000] ^= 1
	os.WriteFile(bad, data, 0o644)
	e.Check("zh")
	r.want(e.State(), 5, 4, 0, 0, 0, false)
	e.Choose(e.Folder())
	r.want(e.State(), 5, 4, 0, 0, 0, false)
	e = r.start()
	r.want(e.State(), 5, 4, 0, 0, 0, false)
	r.want(r.copied(e), 5, 5, 0, 0, 0, true)
	r.sameAsPhone(e)
	if now, _ := os.ReadFile(bad); !bytes.Equal(now, data) {
		t.Fatal("the damaged file was touched")
	}
	r.want(r.start().State(), 5, 5, 0, 0, 0, true)
}

// Two photos with one name: when both have to be brought again they must not
// end up in the same place.
func TestTwinsAfterACheck(t *testing.T) {
	r := newRig(t)
	for i, d := range []string{"DCIM/100APPLE", "DCIM/101APPLE"} {
		r.album(d, "IMG_0001.HEIC", 3_000_000, day(1).Add(time.Duration(i)*time.Minute))
	}
	r.save()
	e := r.start()
	r.copied(e)
	for _, it := range e.plan.items {
		name := filepath.Join(e.root, filepath.FromSlash(it.rel))
		if strings.Contains(it.rel, "(2)") {
			os.Remove(name)
		} else {
			data, _ := os.ReadFile(name)
			data[1000] ^= 1
			os.WriteFile(name, data, 0o644)
		}
	}
	e.Check("zh")
	if e.plan.items[0].rel == e.plan.items[1].rel {
		t.Fatal("two files, one place")
	}
	r.want(r.copied(e), 2, 2, 0, 0, 0, true)
	r.sameAsPhone(e)
}

func TestNoteCannotBeWritten(t *testing.T) {
	r := newRig(t)
	many(r, 4)
	e := r.start()
	os.MkdirAll(e.manifest.path, 0o755) // cannot be opened as a file
	if s := r.copied(e); s.Error != "disk" || s.Bytes != 0 {
		t.Fatalf("%+v", s)
	}
	os.Remove(e.manifest.path)
	s := r.copied(e)
	r.want(s, 4, 4, 0, 0, 0, true)
	if s.Bytes != s.Need || len(r.files()) != 4 {
		t.Fatalf("%d of %d bytes, %d files", s.Bytes, s.Need, len(r.files()))
	}
}

func TestCountFromVersion02IsNotBelieved(t *testing.T) {
	r := newRig(t)
	many(r, 3)
	e := r.start()
	path := scanCachePath(r.cache, e.phone.UDID)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	z, _ := gzip.NewReader(f)
	text, _ := io.ReadAll(z)
	f.Close()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write(bytes.Replace(text, []byte(`"v":2`), []byte(`"v":1`), 1))
	w.Close()
	if loadScanCache(r.cache, e.phone.UDID) == nil {
		t.Fatal("the count was not kept")
	}
	os.WriteFile(path, b.Bytes(), 0o600)
	if loadScanCache(r.cache, e.phone.UDID) != nil {
		t.Fatal("believed a count from version 0.2")
	}
}

func TestCountGoesOnUnderANewNumber(t *testing.T) {
	r := newRig(t)
	many(r, 120)
	r.phone.BlipOnList = 2 // while the folders are listed
	r.want(r.start().State(), 120, 0, 0, 0, 0, false)
	if n := r.phone.Opened["PhotoData/Photos.sqlite"]; n != 1 {
		t.Fatalf("the count started over: the album was read %d times", n)
	}
}

func TestFolderMovedAwayAndBack(t *testing.T) {
	r := newRig(t)
	many(r, 40)
	r.phone.BytesPerSec = 20_000_000
	e := r.start()
	stopAt := func(below, n int) {
		go func() {
			for e.State().Arrived >= below { // the folder has not been looked at yet
				time.Sleep(time.Millisecond)
			}
			for e.State().Arrived < n {
				time.Sleep(time.Millisecond)
			}
			e.Stop()
		}()
	}
	stopAt(1, 10)
	if s := r.copied(e); s.Arrived < 10 || s.Arrived > 30 {
		t.Fatalf("%+v", s)
	}
	away := filepath.Join(r.root, "elsewhere")
	os.Rename(e.root, away)
	before := e.State().Arrived
	stopAt(before, 3)
	if s := r.copied(e); s.Complete || s.Arrived >= before+3 {
		t.Fatalf("still counts what was moved away: %+v", s)
	}
	os.RemoveAll(e.root)
	os.Rename(away, e.root)
	r.phone.BytesPerSec = 0
	opened := r.phone.Asked
	r.want(r.copied(e), 40, 40, 0, 0, 0, true)
	if n := r.phone.Asked - opened; n > 40-before+6 {
		t.Fatalf("brought %d again, %d were there", n, before)
	}
	r.sameAsPhone(e)
	if n := len(r.files()); n != 40 {
		t.Fatalf("%d files", n)
	}
}

func TestVeryLongNames(t *testing.T) {
	r := newRig(t)
	many(r, 3)
	for i, name := range []string{strings.Repeat("n", 248), strings.Repeat("照", 240)} {
		file := fmt.Sprintf("%d.JPG", i)
		r.entry("PhotoData/CPLAssets/group1", file, 1000, day(20+i))
		r.rows[len(r.rows)-1].OriginalName = name + ".JPG"
		r.phone.Add("PhotoData/CPLAssets/group1/"+file, mock.File{Size: 1000, Mod: day(20 + i)})
	}
	r.save()
	e := r.start()
	r.want(r.copied(e), 5, 5, 0, 0, 0, true)
	r.sameAsPhone(e)
}

func TestLostNotesAndCommonNames(t *testing.T) {
	r := newRig(t)
	add := func(file string, size int64, at time.Time) {
		r.entry("PhotoData/CPLAssets/group1", file, size, at)
		r.rows[len(r.rows)-1].OriginalName = "image.jpg"
		r.phone.Add("PhotoData/CPLAssets/group1/"+file, mock.File{Size: size, Mod: day(1)})
	}
	for i := 0; i < 20; i++ {
		add(fmt.Sprintf("%04d.JPG", i), int64(10_000+i), day(1).Add(time.Duration(i)*time.Minute))
	}
	r.save()
	e := r.start()
	r.want(r.copied(e), 20, 20, 0, 0, 0, true)
	os.RemoveAll(filepath.Join(e.root, notes))
	add("0000A.JPG", 9_000, day(2)) // comes first
	r.save()
	r.want(r.copied(r.start()), 21, 21, 0, 0, 0, true)
	if n := len(r.files()); n != 21 {
		t.Fatalf("%d files for 21 photos", n)
	}
}

// Everybody presses everything while the cable drops and the album changes.
func TestStorm(t *testing.T) {
	fewIsMany(t)
	r := newRig(t)
	many(r, 30)
	r.start()
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	e := r.start()
	r.phone.Drops, r.phone.BytesPerSec = 2_000_000, 60_000_000
	r.plugBack(e)
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rnd := rand.New(rand.NewSource(int64(w))); ; {
				select {
				case <-quit:
					return
				case <-time.After(time.Duration(rnd.Intn(40)) * time.Millisecond):
				}
				switch rnd.Intn(12) {
				case 0, 1, 2:
					go e.Copy("zh")
				case 3:
					go e.Check("zh")
				case 4:
					e.Stop()
				case 5:
					e.Choose(filepath.Join(r.root, fmt.Sprint("F", rnd.Intn(3))))
				case 6:
					e.Album(time.Now())
				default:
					if s := e.State(); s.Complete && (s.Total != 31 || s.Arrived != 31) {
						t.Errorf("%+v", s)
					}
				}
			}
		}()
	}
	time.Sleep(4 * time.Second)
	close(quit)
	wg.Wait()
	for i := 0; i < 400 && e.Busy(); i++ {
		e.Stop()
		time.Sleep(25 * time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		if s := r.copied(e); s.Complete {
			r.sameAsPhone(e)
			if s.Bytes != s.Need {
				t.Fatalf("%d of %d bytes", s.Bytes, s.Need)
			}
			return
		}
	}
	t.Fatalf("%+v", e.State())
}
