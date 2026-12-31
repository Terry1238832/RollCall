package library

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// disk is a phone's album database that lies on this computer.
type disk struct {
	file  string
	delay time.Duration
	saved *atomic.Int64 // counts what is moved to the main file: Windows is slow to update its time
	bytes atomic.Int64
	fail  func(end string) error
}

func (d *disk) Stat(end string) (int64, time.Time, error) {
	info, err := os.Stat(d.file + end)
	if err != nil {
		return 0, time.Time{}, fs.ErrNotExist
	}
	if d.saved != nil {
		return info.Size(), time.Unix(d.saved.Load(), 0), nil
	}
	return info.Size(), info.ModTime(), nil
}

func (d *disk) ReadAt(end string, b []byte, off int64) (int, error) {
	if d.fail != nil {
		if err := d.fail(end); err != nil {
			return 0, err
		}
	}
	time.Sleep(d.delay)
	f, err := os.Open(d.file + end)
	if err != nil {
		return 0, fs.ErrNotExist
	}
	defer f.Close()
	n, err := f.ReadAt(b, off)
	if err == io.EOF {
		err = nil
	}
	d.bytes.Add(int64(n))
	return n, err
}

func (d *disk) Lanes(int64) int { return 4 }

// busyAlbum makes an album of n photos in a much larger database.
func busyAlbum(t testing.TB, n int) (*sql.DB, string) {
	file := filepath.Join(t.TempDir(), "Photos.sqlite")
	db, err := sql.Open("sqlite3", URI(file)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		"PRAGMA journal_mode = WAL", "PRAGMA synchronous = OFF", "PRAGMA wal_autocheckpoint = 0",
		`CREATE TABLE ZASSET (Z_PK INTEGER PRIMARY KEY, ZDIRECTORY VARCHAR, ZFILENAME VARCHAR, ZTRASHEDSTATE INTEGER, ZKIND INTEGER, ZDATECREATED TIMESTAMP, ZNOTE VARCHAR)`,
		`CREATE TABLE ZFACES (Z_PK INTEGER PRIMARY KEY, B BLOB)`,
		`CREATE TABLE ZADDITIONALASSETATTRIBUTES (Z_PK INTEGER PRIMARY KEY, ZASSET INTEGER, ZORIGINALFILESIZE INTEGER, B BLOB, ZORIGINALFILENAME VARCHAR)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	tx, _ := db.Begin()
	for i := 1; i <= n; i++ {
		addPhoto(tx, i, 0)
		tx.Exec(`INSERT INTO ZFACES (B) VALUES (randomblob(6000))`)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db, file
}

func addPhoto(tx *sql.Tx, i, trashed int) {
	tx.Exec(`INSERT INTO ZASSET VALUES (?, 'DCIM/100APPLE', ?, ?, 0, 1, ?)`, i, fmt.Sprintf("IMG_%06d.HEIC", i), trashed, strings.Repeat("n", i%300))
	tx.Exec(`INSERT INTO ZADDITIONALASSETATTRIBUTES (ZASSET, ZORIGINALFILESIZE, B, ZORIGINALFILENAME) VALUES (?, 1, randomblob(?), 'same')`, i, 200+i%900)
}

func TestLiveIsTheSameAsACopy(t *testing.T) {
	db, file := busyAlbum(t, 3000)
	d := &disk{file: file}
	read := func(when string) {
		t.Helper()
		d.bytes.Store(0)
		lib, steady, err := Live(d, t.TempDir(), nil)
		if err != nil || !steady || len(lib.Assets) != 3000 || lib.Assets[2999].OriginalName != "same" || lib.Assets[2999].OriginalSize != 1 {
			t.Fatalf("%s: %+v %v %v", when, lib, steady, err)
		}
	}
	read("all in the journal")
	db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	read("empty journal")
	if info, _ := os.Stat(file); d.bytes.Load() > info.Size()/2 {
		t.Fatalf("read %d of %d bytes", d.bytes.Load(), info.Size())
	}
	db.Exec(`UPDATE ZASSET SET ZNOTE = 'x' WHERE Z_PK = 7`)
	read("one change in the journal")
	db.Exec("PRAGMA journal_mode = DELETE")
	read("no journal")
}

// The phone writes as fast as it can, starts its journal over all the time, and
// pages of the tables are split while they are read.
func TestLiveWhileThePhoneWrites(t *testing.T) {
	for _, delay := range []time.Duration{0, 3 * time.Millisecond} {
		const start = 4000
		db, file := busyAlbum(t, start)
		db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		var count, saved atomic.Int64
		count.Store(start)
		quit, done := make(chan bool), make(chan bool)
		go func() {
			defer close(done)
			rnd := rand.New(rand.NewSource(1))
			for k := 1; ; k++ {
				select {
				case <-quit:
					return
				default:
				}
				n := int(count.Load())
				tx, err := db.Begin()
				if err != nil {
					t.Error(err)
					return
				}
				if k%3 == 0 { // two photos at once, always
					addPhoto(tx, n+1, 0)
					addPhoto(tx, n+2, 0)
				}
				for range 6 { // rows grow and shrink, so pages split and merge
					i := 1 + rnd.Intn(n)
					tx.Exec(`UPDATE ZASSET SET ZNOTE = ? WHERE Z_PK = ?`, strings.Repeat("m", rnd.Intn(1500)), i)
					tx.Exec(`UPDATE ZADDITIONALASSETATTRIBUTES SET B = randomblob(?) WHERE Z_PK = ?`, rnd.Intn(3000), i)
					tx.Exec(`UPDATE ZFACES SET B = randomblob(6000) WHERE Z_PK = ?`, i)
				}
				if err := tx.Commit(); err != nil {
					t.Error(err)
					return
				}
				if k%3 == 0 {
					count.Store(int64(n + 2))
				}
				if k%100 == 0 { // the journal starts over about twice a second
					how := "PASSIVE"
					if k%500 == 0 {
						how = "TRUNCATE"
					}
					saved.Add(1)
					db.Exec("PRAGMA wal_checkpoint(" + how + ")")
					saved.Add(1)
				}
				time.Sleep(3 * time.Millisecond)
			}
		}()
		reads, turns := 0, 0
		for began := time.Now(); time.Since(began) < 2500*time.Millisecond; reads++ {
			before := int(count.Load())
			lib, steady, err := Live(&disk{file: file, delay: delay, saved: &saved}, t.TempDir(), nil)
			if err != nil {
				t.Fatalf("read %d: %v", reads, err)
			}
			if !steady {
				turns++
				continue
			}
			if len(lib.Assets) < before || len(lib.Assets)%2 != 0 || len(lib.Assets) > int(count.Load())+2 {
				t.Fatalf("read %d: %d photos, there were %d before", reads, len(lib.Assets), before)
			}
			for i, a := range lib.Assets {
				if a.File != fmt.Sprintf("IMG_%06d.HEIC", i+1) || a.OriginalName != "same" || a.OriginalSize != 1 {
					t.Fatalf("read %d: photo %d is %+v", reads, i+1, a)
				}
			}
		}
		close(quit)
		<-done
		t.Logf("delay %v: %d reads, %d of them not steady, %d photos at the end", delay, reads, turns, count.Load())
		if reads < 3 || turns > reads/4 {
			t.Errorf("only %d of %d reads worked", reads-turns, reads)
		}
	}
}

func TestLiveTellsWhatIsWrong(t *testing.T) {
	if _, _, err := Live(&disk{file: filepath.Join(t.TempDir(), "none")}, t.TempDir(), nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
	file := filepath.Join(t.TempDir(), "Photos.sqlite")
	os.WriteFile(file, []byte(strings.Repeat("not a database", 100)), 0o600)
	if lib, _, err := Live(&disk{file: file}, t.TempDir(), nil); err == nil {
		t.Fatalf("%+v", lib)
	}
	_, file = busyAlbum(t, 1000)
	gone := errors.New("the cable came out")
	n := 0
	d := &disk{file: file, fail: func(end string) error {
		if n++; n == 4 {
			return gone
		}
		return nil
	}}
	if _, _, err := Live(d, t.TempDir(), nil); !errors.Is(err, gone) {
		t.Fatalf("%v", err)
	}
}
