package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/phone"
	"rollcall/internal/win"
)

// localError is a problem on this computer. Trying the next photo won't help.
type localError struct{ error }

func (e localError) Unwrap() error { return e.error }

var (
	errShort    = errors.New("short")
	errMismatch = errors.New("mismatch")
	errStopped  = errors.New("stopped")
)

// hashFile reads a file from this computer and adds what it has read to seen.
func hashFile(ctx context.Context, name string, seen ...*atomic.Int64) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if ctx.Err() != nil {
			return "", errStopped
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		for _, s := range seen {
			s.Add(int64(n))
		}
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// drop forgets a file that did not make it. After a success there is nothing left to drop.
func (e *Engine) drop(f *flight) {
	e.mu.Lock()
	delete(e.flights, f)
	e.mu.Unlock()
	if f.out != nil {
		f.out.Close()
		patiently(func() error { return os.Remove(f.part) })
		f.out = nil
		e.bytes.Add(-f.got.Load())
	}
	f.got.Store(0)
	f.back.Store(0)
	f.check.Store(false)
}

// copyOne brings one file over, or the rest of it after the cable was out. It
// only counts once the bytes read back from this computer's disk are the bytes
// the phone sent.
func (e *Engine) copyOne(ctx context.Context, c *afc.Conn, root string, f *flight) error {
	it := &e.plan.items[f.item]
	target := filepath.Join(root, filepath.FromSlash(it.rel))
	if err := patiently(func() error { return os.MkdirAll(filepath.Dir(target), 0o755) }); err != nil {
		return localError{err}
	}
	info, err := c.Stat("/" + it.phone)
	if err != nil {
		return err
	}
	in, err := c.Open("/" + it.phone)
	if err != nil {
		return err
	}
	inClosed := false
	defer func() {
		if !inClosed && !c.Broken() {
			in.Close()
		}
	}()
	if f.out != nil {
		same := info.Size == f.size && info.Modified.UnixNano() == f.mod
		if same {
			err = in.Skip(f.got.Load())
			if afc.IsConnError(err) {
				return err
			}
		}
		if !same || err != nil {
			e.drop(f) // from the start, then
		}
	}
	if f.out == nil {
		f.part = target + ".part"
		if err := patiently(func() (err error) { f.out, err = os.Create(f.part); return err }); err != nil {
			f.out = nil
			return localError{err}
		}
		f.size, f.mod, f.sum = info.Size, info.Modified.UnixNano(), sha256.New()
		f.lastAt.Store(time.Now().UnixMilli())
		e.mu.Lock()
		e.flights[f] = true
		e.mu.Unlock()
	}
	for {
		if ctx.Err() != nil {
			return errStopped
		}
		data, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if _, err := f.out.Write(data); err != nil {
			return localError{err}
		}
		f.sum.Write(data)
		f.got.Add(int64(len(data)))
		f.lastAt.Store(time.Now().UnixMilli())
		e.bytes.Add(int64(len(data)))
	}
	inClosed = true
	if err := in.Close(); afc.IsConnError(err) {
		return err
	}
	// This also catches a phone that says it went on in the middle and did not.
	if f.got.Load() != info.Size {
		return errShort
	}
	f.check.Store(true)
	f.lastAt.Store(time.Now().UnixMilli())
	if err := f.out.Sync(); err != nil {
		return localError{err}
	}
	if err := f.out.Close(); err != nil {
		return localError{err}
	}
	sum := hex.EncodeToString(f.sum.Sum(nil))
	var back string
	if err := patiently(func() (err error) {
		f.back.Store(0)
		if back, err = hashFile(ctx, f.part, &f.back); errors.Is(err, errStopped) {
			return nil
		}
		return err
	}); err != nil {
		return localError{err}
	}
	if ctx.Err() != nil {
		return errStopped
	}
	if back != sum {
		return errMismatch
	}
	when := e.plan.taken(it)
	if when.Unix() > 0 {
		os.Chtimes(f.part, when, when)
	}
	rel := it.rel
	for n := 2; ; n++ {
		target = filepath.Join(root, filepath.FromSlash(rel))
		_, err := os.Lstat(target)
		if os.IsNotExist(err) {
			// While this waits for a virus scanner somebody else may take the
			// name. Then it is treated like any other file that was there before.
			if err = patiently(func() error { return win.Move(f.part, target) }); err == nil {
				break
			}
			if os.IsExist(err) {
				err = nil
			}
		}
		if err != nil {
			return localError{err}
		}
		if there, err := hashFile(ctx, target); err == nil && there == sum {
			os.Remove(f.part) // already here from an earlier run
			break
		} else if errors.Is(err, errStopped) {
			return err
		}
		rel = fmt.Sprintf("%s (%d)%s", stem(it.rel), n, path.Ext(it.rel))
	}
	f.out = nil
	if err := e.manifest.add(record{Phone: it.phone, Size: info.Size, Mod: info.Modified.UnixNano(), Rel: rel, SHA: sum}); err != nil {
		e.bytes.Add(-f.got.Load()) // it is copied again, and recognised then
		return localError{err}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if it.size != info.Size || !it.mod.Equal(info.Modified) {
		e.moved = true // the phone changed it after the count
	}
	it.rel, it.size, it.mod, it.hash, it.state, it.why = rel, info.Size, info.Modified, sum, arrived, ""
	if it.owner >= 0 && it.owner < len(e.plan.groupOf) {
		if ph := &e.plan.photos[it.owner]; strings.EqualFold(ph.Path(), it.phone) {
			ph.small = it.size < ph.OriginalSize
		}
		e.lastCell.Store(int32(e.plan.groupOf[it.owner]))
	}
	return nil
}

func reason(err error) string {
	switch {
	case errors.Is(err, errShort):
		return "short"
	case errors.Is(err, errMismatch):
		return "mismatch"
	case errors.Is(err, afc.ErrNotFound):
		return "gone"
	case afc.IsConnError(err):
		return "connection"
	}
	return "read"
}

// redial waits for the phone to come back and says why it is waiting.
func (e *Engine) redial(ctx context.Context) (*afc.Conn, error) {
	e.waiting.Add(1)
	defer func() {
		if e.waiting.Add(-1) == 0 {
			e.setPause("")
		}
	}()
	for {
		p, err := phone.Find(e.phone.UDID)
		if err == nil {
			err = p.Prepare()
		}
		if err == nil {
			var c *afc.Conn
			if c, err = p.Dial(); err == nil {
				c.Timeout = e.Timeout
				return c, nil
			}
		}
		e.note("waiting: " + err.Error())
		switch {
		case errors.Is(err, phone.ErrLocked):
			e.setPause("locked")
		case errors.Is(err, phone.ErrTrust), errors.Is(err, phone.ErrDenied):
			e.setPause("trust")
		default:
			e.setPause("unplugged")
		}
		select {
		case <-ctx.Done():
			return nil, errStopped
		case <-time.After(e.Poll):
		}
	}
}

// worker copies what comes out of the queue. It hands back its connection, if
// it still has one, for the last question to the phone: after a few hours the
// phone is locked and may not accept a new one.
func (e *Engine) worker(ctx context.Context, root string, queue <-chan int) (c *afc.Conn, err error) {
	for i := range queue {
		if err = e.bring(ctx, &c, root, i); err != nil {
			break
		}
	}
	return c, err
}

// bring sees one file through, over as many connections as it takes. It only
// returns an error when the whole export cannot go on.
func (e *Engine) bring(ctx context.Context, conn **afc.Conn, root string, i int) error {
	f := &flight{item: i}
	defer e.drop(f)
	broken, tries := 0, 0
	for {
		if ctx.Err() != nil {
			return errStopped
		}
		if *conn == nil {
			c, err := e.redial(ctx)
			if err != nil {
				return err
			}
			*conn = c
		}
		f.retry.Store(int32(tries + broken))
		had := f.got.Load()
		err := e.copyOne(ctx, *conn, root, f)
		if err == nil {
			return nil
		}
		var local localError
		if errors.Is(err, errStopped) || errors.As(err, &local) {
			return err
		}
		if afc.IsConnError(err) && !errors.Is(err, errShort) && !errors.Is(err, errMismatch) {
			(*conn).Close()
			*conn = nil
			if f.got.Load() > had {
				broken = 0 // a long video on a bad cable still gets there, piece by piece
			}
			broken++
		} else {
			e.drop(f)
			tries++
		}
		if tries >= 3 || broken >= 6 {
			log.Printf("%s: %v", e.plan.items[i].phone, err)
			e.mu.Lock()
			e.plan.items[i].state, e.plan.items[i].why = failed, reason(err)
			e.mu.Unlock()
			return nil
		}
	}
}
