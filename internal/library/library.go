// Package library reads a copy of the phone's own photo database. It is what
// lets the app notice photos that exist in the album but not on the phone.
package library

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
)

var ErrUnknownSchema = errors.New("library: unknown database layout")

type Asset struct {
	Dir, File    string // where the phone says the original is, e.g. DCIM/100APPLE, IMG_0001.HEIC
	OriginalName string
	OriginalSize int64
	Video        bool
	Taken        time.Time
	Hidden       bool // in the Hidden album
	Burst        bool // a burst frame nobody picked; the Photos app does not count it
	Favorite     bool
	Zone         int  // seconds east of UTC where it was taken
	Zoned        bool // Zone is known
}

func (a Asset) Path() string { return a.Dir + "/" + a.File }

type Library struct {
	Assets  []Asset
	Trashed map[string]bool // upper-case paths of items in Recently Deleted
	Shared  int             // items that belong to shared albums
	Sent    int             // items someone sent in Messages that were never saved to the library

	// Sum is the same as long as nothing in the album is added, taken away or
	// edited. It is empty if this database does not tell about edits.
	Sum string
}

var coreDataEpoch = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

func columns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id, notNull, pk int
		var name, kind string
		var def any
		if err := rows.Scan(&id, &name, &kind, &notNull, &def, &pk); err != nil {
			return nil, err
		}
		found[name] = true
	}
	return found, rows.Err()
}

// URI names a database file for SQLite. A Windows path must not get a slash in
// front of the drive letter: this build of SQLite would look for "/C:".
func URI(path string) string {
	return "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
}

// Read opens a local copy of Photos.sqlite.
func Read(path string) (*Library, error) {
	db, err := sql.Open("sqlite3", URI(path))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return read(db)
}

const details = "ZADDITIONALASSETATTRIBUTES"

// read goes through both tables from end to end and puts them together here, so
// that Live knows which pages it takes.
func read(db *sql.DB) (*Library, error) {
	table := "ZASSET"
	cols, err := columns(db, table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 { // iOS 13 and earlier
		table = "ZGENERICASSET"
		if cols, err = columns(db, table); err != nil {
			return nil, err
		}
	}
	for _, need := range []string{"Z_PK", "ZDIRECTORY", "ZFILENAME", "ZTRASHEDSTATE", "ZKIND"} {
		if !cols[need] {
			return nil, ErrUnknownSchema
		}
	}
	extra, err := columns(db, details)
	if err != nil {
		return nil, err
	}
	pick := func(have bool, column, otherwise string) string {
		if have {
			return column
		}
		return otherwise
	}

	type detail struct {
		name string
		size int64
		zone sql.NullInt64
	}
	about := map[int64]detail{}
	if extra["ZASSET"] {
		rows, err := db.Query(fmt.Sprintf(`SELECT COALESCE(ZASSET,0), COALESCE(%s,''), COALESCE(%s,0), %s FROM %s NOT INDEXED`,
			pick(extra["ZORIGINALFILENAME"], "ZORIGINALFILENAME", "''"), pick(extra["ZORIGINALFILESIZE"], "ZORIGINALFILESIZE", "0"),
			pick(extra["ZTIMEZONEOFFSET"], "ZTIMEZONEOFFSET", "NULL"), details))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var asset int64
			var d detail
			if err := rows.Scan(&asset, &d.name, &d.size, &d.zone); err != nil {
				return nil, err
			}
			about[asset] = d
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	}

	edited := pick(cols["ZADJUSTMENTTIMESTAMP"], "ZADJUSTMENTTIMESTAMP", pick(cols["ZMODIFICATIONDATE"], "ZMODIFICATIONDATE", ""))
	rows, err := db.Query(fmt.Sprintf(`SELECT Z_PK, COALESCE(ZDIRECTORY,''), COALESCE(ZFILENAME,''), COALESCE(ZTRASHEDSTATE,0), COALESCE(ZKIND,0),
		COALESCE(%s,0), COALESCE(%s,0), COALESCE(%s,0), %s, COALESCE(%s,0), COALESCE(%s,0), COALESCE(%s,0) FROM %s NOT INDEXED`,
		pick(cols["ZDATECREATED"], "ZDATECREATED", "0"), pick(cols["ZBUNDLESCOPE"], "ZBUNDLESCOPE", "0"),
		pick(cols["ZHIDDEN"], "ZHIDDEN", "0"),
		pick(cols["ZAVALANCHEUUID"] && cols["ZVISIBILITYSTATE"], "ZAVALANCHEUUID IS NOT NULL AND COALESCE(ZVISIBILITYSTATE,0) != 0", "0"),
		pick(cols["ZFAVORITE"], "ZFAVORITE", "0"),
		cmp.Or(edited, "0"), pick(cols["ZADJUSTMENTSSTATE"], "ZADJUSTMENTSSTATE", "0"), table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lib := &Library{Trashed: map[string]bool{}}
	sum := sha256.New()
	for rows.Next() {
		var a Asset
		var key, trashed, kind, scope, hidden, burst, favorite, state int64
		var taken, edit float64
		if err := rows.Scan(&key, &a.Dir, &a.File, &trashed, &kind, &taken, &scope, &hidden, &burst, &favorite, &edit, &state); err != nil {
			return nil, err
		}
		d := about[key]
		fmt.Fprintf(sum, "%d %q %q %d %d %v %d %d %d %d %v %d %v\n", key, a.Dir, a.File, trashed, kind, taken, scope, hidden, burst, favorite, edit, state, d)
		a.OriginalName, a.OriginalSize = d.name, d.size
		a.Dir = strings.Trim(a.Dir, "/")
		if strings.HasPrefix(a.Dir, "CPLAssets") { // some versions leave out the parent
			a.Dir = "PhotoData/" + a.Dir
		}
		a.Hidden, a.Burst, a.Favorite = hidden != 0, burst != 0, favorite != 0
		if d.zone.Valid && d.zone.Int64 >= -14*3600 && d.zone.Int64 <= 14*3600 { // no clock on earth is further off
			a.Zone, a.Zoned = int(d.zone.Int64), true
		}
		if trashed != 0 {
			lib.Trashed[strings.ToUpper(a.Path())] = true
			continue
		}
		if scope != 0 {
			// Scope 3 is "Shared with You". The Photos app shows these among the
			// user's own photos, but the file service cannot reach the files.
			if scope == 3 && !strings.Contains(a.Dir, "PhotoCloudSharingData") {
				lib.Sent++
			} else {
				lib.Shared++
			}
			continue
		}
		a.Video = kind == 1
		if taken != 0 {
			a.Taken = coreDataEpoch.Add(time.Duration(taken * float64(time.Second)))
		}
		lib.Assets = append(lib.Assets, a)
	}
	if edited != "" {
		lib.Sum = fmt.Sprintf("%x", sum.Sum(nil))
	}
	return lib, rows.Err()
}

// firstPages finds the page each of the two tables starts with.
func firstPages(db *sql.DB) (pages []uint32, err error) {
	rows, err := db.Query("SELECT rootpage FROM sqlite_master WHERE type = 'table' AND name IN ('ZASSET', 'ZGENERICASSET', '" + details + "')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var page uint32
		if err := rows.Scan(&page); err != nil {
			return nil, err
		}
		pages = append(pages, page)
	}
	return pages, rows.Err()
}
