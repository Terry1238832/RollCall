// Package afc is a small read-only client for the iPhone's file service.
// There is deliberately no code here that can write to or delete from the phone.
package afc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	magic      = 0x4141504c36414643 // "CFA6LPAA", little endian
	headerSize = 40
	maxPacket  = 64 << 20
	ChunkSize  = 1 << 20

	opStatus    = 0x01
	opReadDir   = 0x03
	opFileInfo  = 0x0a
	opFileOpen  = 0x0d
	opFileRead  = 0x0f
	opFileSeek  = 0x11
	opFileClose = 0x14
	modeRead    = 1
)

// ErrNotFound means the phone answered that the path does not exist.
var ErrNotFound = errors.New("afc: not found")

// StatusError is an answer from the phone, so the connection itself still works.
type StatusError uint64

func (e StatusError) Error() string {
	return fmt.Sprintf("afc: phone answered with status %d", uint64(e))
}

// IsConnError tells a broken cable or stalled phone from a problem with one file.
func IsConnError(err error) bool {
	var status StatusError
	return err != nil && err != io.EOF && !errors.Is(err, ErrNotFound) && !errors.As(err, &status)
}

type Info struct {
	Dir      bool
	Size     int64
	Modified time.Time
	Created  time.Time
}

type Conn struct {
	c       net.Conn
	seq     uint64
	broken  bool
	Timeout time.Duration
}

func New(c net.Conn) *Conn { return &Conn{c: c, Timeout: 30 * time.Second} }

func (c *Conn) Close() error { return c.c.Close() }

// Broken reports whether the connection failed and must be opened again.
func (c *Conn) Broken() bool { return c.broken }

func (c *Conn) call(op uint64, head []byte) (header, payload []byte, err error) {
	defer func() { c.broken = c.broken || IsConnError(err) }()
	if err = c.c.SetDeadline(time.Now().Add(c.Timeout)); err != nil {
		return nil, nil, err
	}
	c.seq++
	out := make([]byte, headerSize+len(head))
	binary.LittleEndian.PutUint64(out[0:], magic)
	binary.LittleEndian.PutUint64(out[8:], uint64(len(out)))
	binary.LittleEndian.PutUint64(out[16:], uint64(len(out)))
	binary.LittleEndian.PutUint64(out[24:], c.seq)
	binary.LittleEndian.PutUint64(out[32:], op)
	copy(out[headerSize:], head)
	if _, err = c.c.Write(out); err != nil {
		return nil, nil, err
	}
	var h [headerSize]byte
	if _, err = io.ReadFull(c.c, h[:]); err != nil {
		return nil, nil, dropped(err)
	}
	total, this := binary.LittleEndian.Uint64(h[8:]), binary.LittleEndian.Uint64(h[16:])
	if binary.LittleEndian.Uint64(h[0:]) != magic || this < headerSize || total < this || total > maxPacket {
		return nil, nil, errors.New("afc: malformed packet")
	}
	body := make([]byte, total-headerSize)
	if _, err = io.ReadFull(c.c, body); err != nil {
		return nil, nil, dropped(err)
	}
	header, payload = body[:this-headerSize], body[this-headerSize:]
	if binary.LittleEndian.Uint64(h[32:]) == opStatus {
		if len(header) < 8 {
			return nil, nil, errors.New("afc: malformed status")
		}
		switch code := binary.LittleEndian.Uint64(header); code {
		case 0:
		case 8:
			return nil, nil, ErrNotFound
		default:
			return nil, nil, StatusError(code)
		}
	}
	return header, payload, nil
}

// dropped keeps a closed connection from looking like the end of a file.
func dropped(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *Conn) List(path string) ([]string, error) {
	_, payload, err := c.call(opReadDir, append([]byte(path), 0))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Split(string(payload), "\x00") {
		// A name can never legitimately contain a separator.
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, `/\`) {
			continue
		}
		names = append(names, n)
	}
	return names, nil
}

func (c *Conn) Stat(path string) (Info, error) {
	_, payload, err := c.call(opFileInfo, append([]byte(path), 0))
	if err != nil {
		return Info{}, err
	}
	var info Info
	size := false
	parts := strings.Split(string(payload), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		n, _ := strconv.ParseInt(parts[i+1], 10, 64)
		switch parts[i] {
		case "st_size":
			info.Size, size = n, true
		case "st_ifmt":
			info.Dir = parts[i+1] == "S_IFDIR"
		case "st_mtime":
			info.Modified = time.Unix(0, n)
		case "st_birthtime":
			info.Created = time.Unix(0, n)
		}
	}
	if !size {
		return Info{}, StatusError(1)
	}
	return info, nil
}

type File struct {
	c      *Conn
	handle uint64
}

func (c *Conn) Open(path string) (*File, error) {
	head := make([]byte, 8, 9+len(path))
	binary.LittleEndian.PutUint64(head, modeRead)
	header, _, err := c.call(opFileOpen, append(append(head, path...), 0))
	if err != nil {
		return nil, err
	}
	if len(header) < 8 {
		return nil, errors.New("afc: malformed open reply")
	}
	return &File{c: c, handle: binary.LittleEndian.Uint64(header)}, nil
}

// Next returns the next chunk, or io.EOF at the end of the file.
func (f *File) Next() ([]byte, error) {
	var head [16]byte
	binary.LittleEndian.PutUint64(head[0:], f.handle)
	binary.LittleEndian.PutUint64(head[8:], ChunkSize)
	_, payload, err := f.c.call(opFileRead, head[:])
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return nil, io.EOF
	}
	return payload, nil
}

// Skip moves to a position counted from the start of the file, so that a long
// video can go on where a dropped connection left it.
func (f *File) Skip(to int64) error {
	var head [24]byte // the middle eight bytes say "from the start"
	binary.LittleEndian.PutUint64(head[0:], f.handle)
	binary.LittleEndian.PutUint64(head[16:], uint64(to))
	_, _, err := f.c.call(opFileSeek, head[:])
	return err
}

// ReadAt fills b from a position in the file. It returns less, and io.EOF, only
// where the file ends.
func (f *File) ReadAt(b []byte, off int64) (n int, err error) {
	if err := f.Skip(off); err != nil {
		return 0, err
	}
	for n < len(b) {
		var head [16]byte
		binary.LittleEndian.PutUint64(head[0:], f.handle)
		binary.LittleEndian.PutUint64(head[8:], uint64(min(len(b)-n, ChunkSize)))
		_, payload, err := f.c.call(opFileRead, head[:])
		if err != nil {
			return n, err
		}
		if len(payload) == 0 {
			return n, io.EOF
		}
		n += copy(b[n:], payload)
	}
	return n, nil
}

func (f *File) Close() error {
	var head [8]byte
	binary.LittleEndian.PutUint64(head[:], f.handle)
	_, _, err := f.c.call(opFileClose, head[:])
	return err
}
