package engine

import (
	"sync/atomic"
	"time"
)

// maxCells caps the squares on the wall. Up to here every photo has its own.
const maxCells = 24000

// group is one square on the wall: neighbouring photos of the same year.
type group struct{ year, from, to int }

var plans atomic.Int64

// lay divides the album into the squares of the wall.
func (p *plan) lay() {
	p.id = plans.Add(1)
	p.perCell = max((len(p.photos)+maxCells-1)/maxCells, 1)
	p.groupOf = make([]int, len(p.photos))
	for i := range p.photos {
		year := p.photos[i].Taken.Local().Year()
		if n := len(p.groups); n > 0 {
			if g := &p.groups[n-1]; g.year == year && g.to-g.from < p.perCell {
				g.to++
				p.groupOf[i] = n - 1
				continue
			}
		}
		p.groupOf[i] = len(p.groups)
		p.groups = append(p.groups, group{year, i, i + 1})
	}
}

// Album says when the photos were taken. The window colours the wall with it and
// has something to tell while the files are on their way. It holds dates and
// counts only: no names, no pictures. Times are minutes on the clock of the
// place where the photo was taken, counted from 1970.
type Album struct {
	ID    int64       `json:"id"`
	Years []AlbumYear `json:"years"` // the same squares as State.Years
	Hours [24]int     `json:"hours"`

	// Below, photos in the Hidden album and burst frames nobody picked are left out.
	First     int64     `json:"first"`
	Last      int64     `json:"last"`
	Days      int       `json:"days"` // days with at least one photo
	Busiest   Day       `json:"busiest"`
	Streak    Streak    `json:"streak"` // most days in a row with a photo
	Night     int       `json:"night"`  // between 23:00 and 5:00
	Favorites int       `json:"favorites"`
	Today     []YearDay `json:"today"` // this day in earlier years
}

type AlbumYear struct {
	Times []int64 `json:"times"`
	Kinds string  `json:"kinds"` // one hex digit per square: 1 video, 2 favorite, 4 no date

	// Only when a square stands for several photos: Times is its latest one,
	// Ends its earliest, and Hours has a bit for every hour of the day in it.
	Ends  []int64  `json:"ends,omitempty"`
	Hours []uint32 `json:"hours,omitempty"`
}

type Day struct {
	Day   int64 `json:"day"` // days since 1970
	Count int   `json:"count"`
}

type Streak struct {
	From int64 `json:"from"`
	Days int   `json:"days"`
}

type YearDay struct {
	Year  int   `json:"year"`
	Day   int64 `json:"day"`
	Count int   `json:"count"`
}

// clock returns the minutes since 1970 that a clock at the place of the photo showed.
func (ph *photo) clock() (int64, bool) {
	if ph.Taken.IsZero() {
		return 0, false
	}
	zone := ph.Zone
	if !ph.Zoned {
		_, zone = ph.Taken.Local().Zone()
	}
	return floor(ph.Taken.Unix()+int64(zone), 60), true
}

func floor(a, b int64) int64 {
	if a%b < 0 {
		return a/b - 1
	}
	return a / b
}

// Album describes the photos that were counted, or returns nil before that.
func (e *Engine) Album(now time.Time) *Album {
	e.mu.Lock()
	p := e.plan
	e.mu.Unlock()
	if p == nil {
		return nil
	}
	a := &Album{ID: p.id, Years: []AlbumYear{}, Today: []YearDay{}} // photos and groups never change after the count
	year := 0
	var kinds []byte
	flush := func() {
		if n := len(a.Years); n > 0 {
			a.Years[n-1].Kinds, kinds = string(kinds), nil
		}
	}
	for i, g := range p.groups {
		if i == 0 || g.year != year {
			flush()
			year = g.year
			a.Years = append(a.Years, AlbumYear{})
		}
		var last, first int64
		var hours uint32
		kind := 4
		for k := g.from; k < g.to; k++ {
			ph := &p.photos[k]
			if p.perCell == 1 && ph.Video {
				kind |= 1
			}
			// A square lights up for its favorite, unless that is a hidden one.
			if ph.Favorite && (p.perCell == 1 || !ph.Hidden && !ph.Burst) {
				kind |= 2
			}
			at, ok := ph.clock()
			if !ok {
				continue
			}
			if kind&4 != 0 || at > last {
				last = at
			}
			if kind&4 != 0 || at < first {
				first = at
			}
			kind &^= 4
			hours |= 1 << ((at - floor(at, 1440)*1440) / 60)
		}
		y := &a.Years[len(a.Years)-1]
		y.Times = append(y.Times, last)
		if p.perCell > 1 {
			y.Ends, y.Hours = append(y.Ends, first), append(y.Hours, hours)
		}
		kinds = append(kinds, "01234567"[kind])
	}
	flush()

	days := map[int64]int{}
	dated := false
	for i := range p.photos {
		ph := &p.photos[i]
		at, ok := ph.clock()
		if !ok {
			continue
		}
		day := floor(at, 1440)
		hour := (at - day*1440) / 60
		a.Hours[hour]++
		if ph.Hidden || ph.Burst {
			continue
		}
		if !dated || at < a.First {
			a.First = at
		}
		if !dated || at > a.Last {
			a.Last = at
		}
		dated = true
		days[day]++
		if hour >= 23 || hour < 5 {
			a.Night++
		}
		if ph.Favorite {
			a.Favorites++
		}
	}
	a.Days = len(days)
	for day, n := range days {
		if n > a.Busiest.Count || n == a.Busiest.Count && day > a.Busiest.Day {
			a.Busiest = Day{day, n}
		}
		if days[day-1] > 0 {
			continue // not the start of a run
		}
		run := 1
		for days[day+int64(run)] > 0 {
			run++
		}
		if run > a.Streak.Days || run == a.Streak.Days && day > a.Streak.From {
			a.Streak = Streak{day, run}
		}
	}
	for y := now.Year() - 1; dated && y >= time.Unix(a.First*60, 0).UTC().Year(); y-- {
		then := time.Date(y, now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		if then.Day() != now.Day() { // 29 February
			continue
		}
		if day := floor(then.Unix(), 86400); days[day] > 0 {
			a.Today = append(a.Today, YearDay{y, day, days[day]})
		}
	}
	return a
}
