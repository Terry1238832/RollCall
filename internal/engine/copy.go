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
	"sync/atomic"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/phone"
)

// localError is a problem on this computer. Trying the next photo won't help.
type localError struct{ error }

func (e localError) Unwrap() error { return e.error }

var (
	errShort    = errors.New("short")
	errMismatch = errors.New("mismatch")
	errStopped  = errors.New("stopped")
)

// hashFile reads a file from this computer. seen may be nil.
func hashFile(ctx context.Context, name string, seen *atomic.Int64) (string, error) {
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
		if seen != nil {
			seen.Add(int64(n))
		}
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// copyOne brings one file over. It only counts once the bytes read back from
// this computer's disk are the bytes the phone sent.
func (e *Engine) copyOne(ctx context.Context, c *afc.Conn, root string, i, retry int) (err error) {
	it := &e.plan.items[i]
	target := filepath.Join(root, filepath.FromSlash(it.rel))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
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
	part := target + ".part"
	out, err := os.Create(part)
	if err != nil {
		return localError{err}
	}
	fly := &flight{item: i, retry: retry}
	fly.lastAt.Store(time.Now().UnixMilli())
	e.mu.Lock()
	e.flights[fly] = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.flights, fly)
		e.mu.Unlock()
	}()
	var got int64
	defer func() {
		if err != nil {
			out.Close()
			os.Remove(part)
			e.bytes.Add(-got)
		}
	}()
	h := sha256.New()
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
		if _, err := out.Write(data); err != nil {
			return localError{err}
		}
		h.Write(data)
		got += int64(len(data))
		fly.got.Store(got)
		fly.lastAt.Store(time.Now().UnixMilli())
		e.bytes.Add(int64(len(data)))
	}
	inClosed = true
	if err := in.Close(); afc.IsConnError(err) {
		return err
	}
	if got != info.Size {
		return errShort
	}
	fly.check.Store(true)
	fly.lastAt.Store(time.Now().UnixMilli())
	if err := out.Sync(); err != nil {
		return localError{err}
	}
	if err := out.Close(); err != nil {
		return localError{err}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	back, err := hashFile(ctx, part, &fly.back)
	if err != nil {
		if errors.Is(err, errStopped) {
			return err
		}
		return localError{err}
	}
	if back != sum {
		return errMismatch
	}
	when := e.plan.taken(it)
	if when.Unix() > 0 {
		os.Chtimes(part, when, when)
	}
	rel := it.rel
	for n := 2; ; n++ {
		target = filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Lstat(target); err != nil {
			if os.IsNotExist(err) {
				if err := os.Rename(part, target); err != nil {
					return localError{err}
				}
				break
			}
			return localError{err}
		}
		if there, err := hashFile(ctx, target, nil); err == nil && there == sum {
			os.Remove(part) // already here from an earlier run
			break
		}
		rel = fmt.Sprintf("%s (%d)%s", stem(it.rel), n, path.Ext(it.rel))
	}
	if err := e.manifest.add(record{Phone: it.phone, Size: info.Size, Mod: info.Modified.UnixNano(), Rel: rel, SHA: sum}); err != nil {
		return localError{err}
	}
	e.mu.Lock()
	it.rel, it.size, it.mod, it.hash, it.state, it.why = rel, info.Size, info.Modified, sum, arrived, ""
	if it.owner >= 0 && it.owner < len(e.plan.groupOf) {
		e.lastCell.Store(int32(e.plan.groupOf[it.owner]))
	}
	e.mu.Unlock()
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

func (e *Engine) worker(ctx context.Context, root string, queue <-chan int) error {
	var c *afc.Conn
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	for i := range queue {
		broken, tries := 0, 0
		for {
			if ctx.Err() != nil {
				return errStopped
			}
			if c == nil {
				var err error
				if c, err = e.redial(ctx); err != nil {
					return err
				}
			}
			err := e.copyOne(ctx, c, root, i, tries+broken)
			if err == nil {
				break
			}
			var local localError
			if errors.Is(err, errStopped) || errors.As(err, &local) {
				return err
			}
			if afc.IsConnError(err) && !errors.Is(err, errShort) && !errors.Is(err, errMismatch) {
				c.Close()
				c = nil
				broken++
			} else {
				tries++
			}
			if tries >= 3 || broken >= 6 {
				log.Printf("%s: %v", e.plan.items[i].phone, err)
				e.mu.Lock()
				e.plan.items[i].state, e.plan.items[i].why = failed, reason(err)
				e.mu.Unlock()
				break
			}
		}
	}
	return nil
}
