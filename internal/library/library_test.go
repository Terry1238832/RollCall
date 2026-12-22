package library

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestURI(t *testing.T) {
	for in, want := range map[string]string{
		"C:/Users/小林/a b#1%.sqlite": "file:C:/Users/%E5%B0%8F%E6%9E%97/a%20b%231%25.sqlite",
		"/tmp/x?.sqlite":            "file:/tmp/x%3F.sqlite",
	} {
		if got := URI(in); got != want {
			t.Errorf("URI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOldTableAndUnknownLayout(t *testing.T) {
	file := filepath.Join(t.TempDir(), "Photos.sqlite")
	db, err := sql.Open("sqlite3", URI(file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE OTHER (A)`); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(file); !errors.Is(err, ErrUnknownSchema) {
		t.Fatalf("unknown layout: %v", err)
	}
	db.Exec(`CREATE TABLE ZGENERICASSET (Z_PK INTEGER PRIMARY KEY, ZDIRECTORY VARCHAR, ZFILENAME VARCHAR, ZTRASHEDSTATE INTEGER, ZKIND INTEGER, ZDATECREATED TIMESTAMP)`)
	db.Exec(`INSERT INTO ZGENERICASSET VALUES (1,'DCIM/100APPLE','IMG_1.JPG',0,0,0.5),(2,'DCIM/100APPLE','IMG_2.MOV',1,1,1)`)
	db.Close()
	lib, err := Read(file)
	if err != nil || len(lib.Assets) != 1 || !lib.Trashed["DCIM/100APPLE/IMG_2.MOV"] || lib.Assets[0].Taken.Year() != 2001 {
		t.Fatalf("%+v %v", lib, err)
	}
}
