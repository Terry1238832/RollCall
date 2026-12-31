package engine

import (
	"errors"
	"io"
	"io/fs"
	"sync"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/library"
	"rollcall/internal/phone"
)

const albumFile = "/PhotoData/Photos.sqlite"

// album lets library.Live read the phone's photo database over a few
// connections at once.
type album struct {
	ph   *phone.Phone
	taps []*tap
	mu   sync.Mutex
	free chan *tap
	lost error // the phone cannot be reached any more
}

type tap struct {
	c    *afc.Conn
	f    *afc.File // the main file, once it was needed
	mine bool      // opened here, so it is closed here
}

var _ library.Source = (*album)(nil)

// openAlbum uses the connections it is given, which works even when the phone
// has been locked meanwhile, and opens one if there are none.
func openAlbum(ph *phone.Phone, open ...*afc.Conn) (*album, error) {
	a := &album{ph: ph, free: make(chan *tap, scanners+len(open))}
	for _, c := range open {
		if !c.Broken() {
			a.add(&tap{c: c})
		}
	}
	if len(a.taps) == 0 {
		c, err := redialed(ph)
		if err != nil {
			return nil, err
		}
		a.add(&tap{c: c, mine: true})
	}
	return a, nil
}

func (a *album) add(t *tap) {
	a.taps = append(a.taps, t)
	a.free <- t
}

func (a *album) Close() {
	for _, t := range a.taps {
		t.close()
	}
}

func (t *tap) close() {
	if t.f != nil && !t.c.Broken() {
		t.f.Close()
	}
	t.f = nil
	if t.mine {
		t.c.Close()
	}
}

func (a *album) Lanes(bytes int64) int {
	for bytes > 4<<20 && len(a.taps) < scanners {
		c, err := a.ph.Dial()
		if err != nil {
			break // a locked phone lets nobody new in, and it works with fewer
		}
		a.add(&tap{c: c, mine: true})
	}
	return len(a.taps)
}

func (a *album) gone() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lost
}

// do runs work on a free connection, and again on a new one if the cable had a
// hiccup. Once that was of no use nothing else is tried: whoever pulls the cable
// when the last photo is there should not have to wait for every step to fail.
func (a *album) do(work func(t *tap) error) error {
	t := <-a.free
	defer func() { a.free <- t }()
	if err := a.gone(); err != nil {
		return err
	}
	err := work(t)
	for try := 0; afc.IsConnError(err) && a.gone() == nil && try < 4; try++ {
		time.Sleep(time.Duration(try) * time.Second)
		c, lost := redialed(a.ph)
		if lost != nil {
			continue
		}
		t.close()
		t.c, t.mine = c, true
		err = work(t)
	}
	if afc.IsConnError(err) {
		a.mu.Lock()
		a.lost = err
		a.mu.Unlock()
	}
	if errors.Is(err, afc.ErrNotFound) {
		return fs.ErrNotExist
	}
	return err
}

func (a *album) Stat(end string) (size int64, mod time.Time, err error) {
	err = a.do(func(t *tap) error {
		info, err := t.c.Stat(albumFile + end)
		size, mod = info.Size, info.Modified
		return err
	})
	return size, mod, err
}

func (a *album) ReadAt(end string, b []byte, off int64) (n int, err error) {
	err = a.do(func(t *tap) (err error) {
		f := t.f
		if end != "" || f == nil {
			if f, err = t.c.Open(albumFile + end); err != nil {
				return err
			}
			if end == "" {
				t.f = f
			} else { // the phone may put another file in its place
				defer func() {
					if !t.c.Broken() {
						f.Close()
					}
				}()
			}
		}
		if n, err = f.ReadAt(b, off); err == io.EOF {
			err = nil
		}
		return err
	})
	return n, err
}
