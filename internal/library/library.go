// Package library reads a copy of the phone's own photo database. It is what
// lets the app notice photos that exist in the album but not on the phone.
package library

import (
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
	for _, need := range []string{"ZDIRECTORY", "ZFILENAME", "ZTRASHEDSTATE", "ZKIND"} {
		if !cols[need] {
			return nil, ErrUnknownSchema
		}
	}
	extra, err := columns(db, "ZADDITIONALASSETATTRIBUTES")
	if err != nil {
		return nil, err
	}
	pick := func(have bool, column, otherwise string) string {
		if have {
			return column
		}
		return otherwise
	}
	join := ""
	if extra["ZASSET"] {
		join = "LEFT JOIN ZADDITIONALASSETATTRIBUTES x ON x.ZASSET = a.Z_PK"
	}
	query := fmt.Sprintf(`SELECT COALESCE(a.ZDIRECTORY,''), COALESCE(a.ZFILENAME,''), COALESCE(a.ZTRASHEDSTATE,0), COALESCE(a.ZKIND,0),
		COALESCE(%s,0), COALESCE(%s,0), COALESCE(%s,''), COALESCE(%s,0), COALESCE(%s,0), %s, COALESCE(%s,0), %s FROM %s a %s`,
		pick(cols["ZDATECREATED"], "a.ZDATECREATED", "0"), pick(cols["ZBUNDLESCOPE"], "a.ZBUNDLESCOPE", "0"),
		pick(join != "" && extra["ZORIGINALFILENAME"], "x.ZORIGINALFILENAME", "''"),
		pick(join != "" && extra["ZORIGINALFILESIZE"], "x.ZORIGINALFILESIZE", "0"),
		pick(cols["ZHIDDEN"], "a.ZHIDDEN", "0"),
		pick(cols["ZAVALANCHEUUID"] && cols["ZVISIBILITYSTATE"], "a.ZAVALANCHEUUID IS NOT NULL AND COALESCE(a.ZVISIBILITYSTATE,0) != 0", "0"),
		pick(cols["ZFAVORITE"], "a.ZFAVORITE", "0"),
		pick(join != "" && extra["ZTIMEZONEOFFSET"], "x.ZTIMEZONEOFFSET", "NULL"), table, join)
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lib := &Library{Trashed: map[string]bool{}}
	for rows.Next() {
		var a Asset
		var trashed, kind, scope, hidden, burst, favorite int64
		var zone sql.NullInt64
		var taken float64
		if err := rows.Scan(&a.Dir, &a.File, &trashed, &kind, &taken, &scope, &a.OriginalName, &a.OriginalSize, &hidden, &burst, &favorite, &zone); err != nil {
			return nil, err
		}
		a.Dir = strings.Trim(a.Dir, "/")
		if strings.HasPrefix(a.Dir, "CPLAssets") { // some versions leave out the parent
			a.Dir = "PhotoData/" + a.Dir
		}
		a.Hidden, a.Burst, a.Favorite = hidden != 0, burst != 0, favorite != 0
		if zone.Valid && zone.Int64 >= -14*3600 && zone.Int64 <= 14*3600 { // no clock on earth is further off
			a.Zone, a.Zoned = int(zone.Int64), true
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
	return lib, rows.Err()
}
