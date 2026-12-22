package ui

import (
	"fmt"
	"math/rand"
	"time"

	"rollcall/internal/library"
	"rollcall/internal/mock"
)

// demoPhone fills a pretend iPhone with eight years of made-up files.
func demoPhone(complete bool) (*mock.Phone, error) {
	p, err := mock.New()
	if err != nil {
		return nil, err
	}
	p.BytesPerSec = 12 << 20
	r := rand.New(rand.NewSource(7))
	life := rand.New(rand.NewSource(11)) // when people take photos
	var rows []mock.Row
	n := 0
	for year, count := range []int{38, 96, 71, 152, 214, 263, 301, 233} {
		start := time.Date(2019+year, 1, 4, 0, 0, 0, 0, time.Local)
		outing, minute := 0, 0
		for i := 0; i < count; i++ {
			n++
			r.Intn(600) // keeps the rest of the demo as it always was
			if outing == 0 {
				outing = 1 + life.Intn(14)
				minute = []int{430, 520, 640, 750, 830, 930, 1010, 1060, 1090, 1120, 1170, 1250, 1330, 1400}[life.Intn(14)]
			}
			outing--
			minute = min(minute+life.Intn(9), 1439)
			day := int(float64(i-i%(1+life.Intn(4))) / float64(count) * 345)
			taken := start.AddDate(0, 0, day).Add(time.Duration(minute) * time.Minute)
			dir := fmt.Sprintf("DCIM/%dAPPLE", 100+n/500)
			name := fmt.Sprintf("IMG_%04d.HEIC", n)
			size := int64(60_000 + r.Intn(120_000))
			video := r.Intn(12) == 0
			if video {
				name, size = fmt.Sprintf("IMG_%04d.MOV", n), size*4
			}
			row := mock.Row{Asset: library.Asset{Dir: dir, File: name, OriginalName: name, OriginalSize: size, Video: video, Taken: taken}}
			row.Hidden, row.Burst, row.Favorite = n%450 == 0, n > 1200 && n < 1212, life.Intn(24) == 0
			f := mock.File{Size: size, Mod: taken}
			// Old photos tend to be the ones the phone has moved to iCloud.
			gone := !complete && year < 5 && (i/9)%7 == year%7
			switch {
			case gone:
			case !complete && (n == 640 || n == 811):
				f.Error = true
				fallthrough
			default:
				if !complete && !video && year < 6 && r.Intn(90) == 0 {
					row.OriginalSize = size * 6
				}
				p.Add(dir+"/"+name, f)
				if !video && r.Intn(4) == 0 {
					p.Add(fmt.Sprintf("%s/IMG_%04d.MOV", dir, n), mock.File{Size: size, Mod: taken})
				}
			}
			rows = append(rows, row)
		}
	}
	return p, p.SetLibrary(rows)
}
