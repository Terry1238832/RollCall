package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
}

func newRig(t *testing.T) *rig {
	p, err := mock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	t.Setenv("USBMUXD_SOCKET_ADDRESS", p.Address())
	return &rig{T: t, phone: p, root: t.TempDir()}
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
	e.Poll, e.Timeout = 20*time.Millisecond, 5*time.Second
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

func TestScanCacheInstantResumeAndStaleGuard(t *testing.T) {
	r := newRig(t)
	many(r, 6)
	e := r.start()
	if s := e.State(); s.Cached || s.Total != 6 {
		t.Fatalf("first run should not be cached: %+v", s)
	}
	openedBefore := r.phone.Opened["PhotoData/Photos.sqlite"]

	// Second launch with unchanged DB hits the scan cache without re-reading Photos.sqlite.
	e2 := r.start()
	if s := e2.State(); !s.Cached || s.Stale || s.Total != 6 {
		t.Fatalf("second run should hit fresh cache: %+v", s)
	}
	if r.phone.Opened["PhotoData/Photos.sqlite"] != openedBefore {
		t.Fatalf("expected cache hit without re-reading Photos.sqlite")
	}

	// Simulate the phone's album changing while there are still uncopied photos:
	// cache still loads immediately to resume, but marks Stale and refuses Complete.
	r.album("DCIM/100APPLE", "IMG_0099.HEIC", 300_000, day(15))
	r.save()
	e3 := r.start()
	if s := e3.State(); !s.Cached || !s.Stale || s.Total != 6 {
		t.Fatalf("expected stale cache resume: %+v", s)
	}
	doneStale := r.copied(e3)
	if doneStale.Complete || !doneStale.Stale || doneStale.Arrived != 6 {
		t.Fatalf("stale cache must never claim complete: %+v", doneStale)
	}
	if rep, _ := os.ReadFile(e3.ReportFile()); strings.Contains(string(rep), "全部到齐：") {
		t.Fatalf("stale report must not claim all here:\n%s", rep)
	}

	// Explicit recount (NoCache) discovers the 7th photo and reaches Complete.
	e4 := New(r.root)
	e4.Poll, e4.Timeout, e4.NoCache = 20*time.Millisecond, 5*time.Second, true
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	e4.Run(ctx)
	if s := e4.State(); s.Cached || s.Stale || s.Total != 7 || s.Arrived != 6 {
		t.Fatalf("fresh recount state: %+v", s)
	}
	r.want(r.copied(e4), 7, 7, 0, 0, 0, true)
}

func TestManifestSkipsStatWhenUpgradingWithoutScanCache(t *testing.T) {
	r := newRig(t)
	many(r, 8)
	e := r.start()
	r.want(r.copied(e), 8, 8, 0, 0, 0, true)

	// Delete only .scan.gz (simulating upgrading from v0.2.1 where only .jsonl exists).
	os.Remove(scanCachePath(e.Folder(), e.phone.UDID))

	e2 := r.start()
	s := e2.State()
	r.want(s, 8, 8, 0, 0, 0, true)
	if s.Cached {
		t.Fatal("expected fresh scan when .scan.gz was removed")
	}
	// Fresh scan must have written .scan.gz so the next launch is instant.
	if _, err := os.Stat(scanCachePath(e2.Folder(), e2.phone.UDID)); err != nil {
		t.Fatalf("expected scan cache to be saved: %v", err)
	}
}

func TestCorruptScanCacheFallsBackSafely(t *testing.T) {
	r := newRig(t)
	many(r, 4)
	e := r.start()
	path := scanCachePath(e.Folder(), e.phone.UDID)
	// Write corrupt garbage to .scan.gz; next start must cleanly rescan without panicking.
	if err := os.WriteFile(path, []byte("not-gzip-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2 := r.start()
	if s := e2.State(); s.Cached || s.Total != 4 {
		t.Fatalf("expected clean fallback scan, got %+v", s)
	}
}

func TestReEditedSidecarNotSkippedByManifestStatSkip(t *testing.T) {
	r := newRig(t)
	r.album("DCIM/100APPLE", "IMG_0001.HEIC", 200_000, day(1))
	r.phone.Add("DCIM/100APPLE/IMG_0001.AAE", mock.File{Size: 600, Mod: day(1)})
	r.phone.Add("PhotoData/Mutations/DCIM/100APPLE/IMG_0001/Adjustments/FullSizeRender.heic", mock.File{Size: 150_000, Mod: day(1)})
	r.save()

	e := r.start()
	r.want(r.copied(e), 1, 1, 0, 0, 0, true)

	// Re-edit the photo in place on the phone and drop .scan.gz to exercise manifest stat-skip.
	r.phone.Add("DCIM/100APPLE/IMG_0001.AAE", mock.File{Size: 950, Mod: day(2)})
	r.phone.Add("PhotoData/Mutations/DCIM/100APPLE/IMG_0001/Adjustments/FullSizeRender.heic", mock.File{Size: 185_000, Mod: day(2)})
	os.Remove(scanCachePath(e.Folder(), e.phone.UDID))

	e2 := r.start()
	if s := e2.State(); s.Todo != 2 || s.Complete {
		t.Fatalf("expected re-edited sidecar & render to be re-statted and queued, got %+v", s)
	}
	r.want(r.copied(e2), 1, 1, 0, 0, 0, true)
}
