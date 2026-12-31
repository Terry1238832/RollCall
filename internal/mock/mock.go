// Package mock is a pretend iPhone. It speaks the same USB protocol as a real
// one, so tests and the demo run the app's real code from the cable upwards.
package mock

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"rollcall/internal/library"
	"rollcall/internal/plist"

	"github.com/ncruces/go-sqlite3/driver"
)

type File struct {
	Size  int64
	Data  []byte // used when set, otherwise the content is generated from the path
	Mod   time.Time
	Error bool  // reading fails
	Short int64 // the phone delivers this many bytes too few
}

type Phone struct {
	mu       sync.Mutex
	files    map[string]*File
	dirs     map[string]map[string]bool
	conns    map[net.Conn]bool
	records  map[string][]byte
	key      *rsa.PrivateKey
	cert     tls.Certificate
	listener net.Listener
	sent     int64

	Unplugged   bool
	TrustAfter  int   // how often the pairing question is still open
	CutAfter    int64 // unplug after this many bytes
	StallAfter  int64 // stop answering reads after this many bytes, once
	BytesPerSec int64
	Opened      map[string]int
}

const service = 49200

func New() (*Phone, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	p := &Phone{files: map[string]*File{}, dirs: map[string]map[string]bool{"": {}}, conns: map[net.Conn]bool{}, records: map[string][]byte{}, key: key,
		cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, Opened: map[string]int{}}
	p.listener, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := p.listener.Accept()
			if err != nil {
				return
			}
			go p.mux(c)
		}
	}()
	return p, nil
}

func (p *Phone) Address() string { return p.listener.Addr().String() }
func (p *Phone) Close()          { p.listener.Close(); p.Unplug() }

// Add puts a file on the phone. Paths look like DCIM/100APPLE/IMG_0001.HEIC.
func (p *Phone) Add(name string, f File) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f.Data != nil {
		f.Size = int64(len(f.Data))
	}
	if f.Mod.IsZero() {
		f.Mod = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	}
	name = strings.Trim(name, "/")
	p.files[name] = &f
	for child := name; child != "."; child = path.Dir(child) {
		parent := path.Dir(child)
		if parent == "." {
			parent = ""
		}
		if p.dirs[parent] == nil {
			p.dirs[parent] = map[string]bool{}
		}
		p.dirs[parent][path.Base(child)] = true
	}
}

type Row struct {
	library.Asset
	Trashed, Shared bool
	Sent            bool // in "Shared with You", never saved
}

// SetLibrary writes the phone's photo database.
func (p *Phone) SetLibrary(rows []Row) error {
	dir, err := os.MkdirTemp("", "mock")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "Photos.sqlite")
	db, err := driver.Open(library.URI(file))
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	tx.Exec(`CREATE TABLE ZASSET (Z_PK INTEGER PRIMARY KEY, ZDIRECTORY VARCHAR, ZFILENAME VARCHAR, ZTRASHEDSTATE INTEGER, ZKIND INTEGER, ZDATECREATED TIMESTAMP, ZBUNDLESCOPE INTEGER, ZHIDDEN INTEGER, ZAVALANCHEUUID VARCHAR, ZVISIBILITYSTATE INTEGER, ZFAVORITE INTEGER)`)
	tx.Exec(`CREATE TABLE ZADDITIONALASSETATTRIBUTES (Z_PK INTEGER PRIMARY KEY, ZASSET INTEGER, ZORIGINALFILENAME VARCHAR, ZORIGINALFILESIZE INTEGER, ZTIMEZONEOFFSET INTEGER)`)
	epoch := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	flag := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	for i, r := range rows {
		var burst, zone any
		if r.Burst {
			burst = "burst"
		}
		if r.Zoned {
			zone = r.Zone
		}
		if _, err := tx.Exec(`INSERT INTO ZASSET VALUES(?,?,?,?,?,?,?,?,?,?,?)`, i+1, r.Dir, r.File, flag(r.Trashed), flag(r.Video), r.Taken.Sub(epoch).Seconds(), 2*flag(r.Shared)+3*flag(r.Sent), flag(r.Hidden), burst, 2*flag(r.Burst), flag(r.Favorite)); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO ZADDITIONALASSETATTRIBUTES VALUES(?,?,?,?,?)`, i+1, i+1, r.OriginalName, r.OriginalSize, zone); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.Close()
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	mod := time.Now()
	p.mu.Lock()
	if prev := p.files["PhotoData/Photos.sqlite"]; prev != nil && !mod.After(prev.Mod) {
		mod = prev.Mod.Add(time.Second)
	}
	p.mu.Unlock()
	p.Add("PhotoData/Photos.sqlite", File{Data: data, Mod: mod})
	return nil
}

// Content is what the phone delivers for a generated file.
func Content(name string, size int64) []byte {
	block := make([]byte, 4096)
	seed := uint64(14695981039346656037)
	for _, c := range []byte(strings.Trim(name, "/")) {
		seed = (seed ^ uint64(c)) * 1099511628211
	}
	for i := 0; i < len(block); i += 8 {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		binary.LittleEndian.PutUint64(block[i:], seed)
	}
	out := make([]byte, size)
	for i := int64(0); i < size; i += int64(len(block)) {
		copy(out[i:], block)
	}
	return out
}

func (p *Phone) Unplug() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Unplugged = true
	for c := range p.conns {
		c.Close()
	}
	p.conns = map[net.Conn]bool{}
}

func (p *Phone) Plug() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Unplugged = false
}

func (p *Phone) mux(c net.Conn) {
	defer c.Close()
	for {
		head := make([]byte, 16)
		if _, err := io.ReadFull(c, head); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(head)-16)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		request, err := plist.Decode(body)
		if err != nil {
			return
		}
		reply := plist.Dict{"MessageType": "Result", "Number": 0}
		var next func(net.Conn)
		p.mu.Lock()
		switch plist.String(request, "MessageType") {
		case "ListDevices":
			list := []any{}
			if !p.Unplugged {
				list = append(list, plist.Dict{"DeviceID": 7, "MessageType": "Attached", "Properties": plist.Dict{
					"ConnectionType": "USB", "DeviceID": 7, "SerialNumber": "00008140-MOCK", "ProductID": 4776, "LocationID": 1, "ConnectionSpeed": 480000000}})
			}
			reply = plist.Dict{"DeviceList": list}
		case "ReadBUID":
			reply = plist.Dict{"BUID": "MOCK-BUID"}
		case "ReadPairRecord":
			if r := p.records[plist.String(request, "PairRecordID")]; r != nil {
				reply = plist.Dict{"PairRecordData": r}
			} else {
				reply["Number"] = 2
			}
		case "SavePairRecord":
			p.records[plist.String(request, "PairRecordID")] = plist.Bytes(request, "PairRecordData")
		case "Connect":
			n := plist.Int(request, "PortNumber")
			switch port := (n&0xff)<<8 | n>>8; {
			case p.Unplugged:
				reply["Number"] = 2
			case port == 62078:
				next = p.lockdown
			case port == service:
				next = p.afc
			default:
				reply["Number"] = 3
			}
			if next != nil {
				p.conns[c] = true
			}
		}
		p.mu.Unlock()
		out := plist.Encode(reply)
		for i, v := range []uint32{uint32(16 + len(out)), 1, 8, binary.LittleEndian.Uint32(head[12:])} {
			binary.LittleEndian.PutUint32(head[4*i:], v)
		}
		if _, err := c.Write(append(head, out...)); err != nil {
			return
		}
		if next != nil {
			next(c)
			p.mu.Lock()
			delete(p.conns, c)
			p.mu.Unlock()
			return
		}
	}
}

func (p *Phone) secure(c net.Conn) net.Conn {
	return tls.Server(c, &tls.Config{Certificates: []tls.Certificate{p.cert}, ClientAuth: tls.RequireAnyClientCert})
}

func (p *Phone) lockdown(c net.Conn) {
	trusted := false
	for {
		var head [4]byte
		if _, err := io.ReadFull(c, head[:]); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(head[:]))
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		request, err := plist.Decode(body)
		if err != nil {
			return
		}
		name := plist.String(request, "Request")
		reply, upgrade := plist.Dict{"Request": name}, false
		p.mu.Lock()
		switch name {
		case "QueryType":
			reply["Type"] = "com.apple.mobile.lockdown"
		case "GetValue":
			values := plist.Dict{"DeviceName": "小林的 iPhone", "ProductType": "iPhone17,1", "ProductVersion": "27.2", "WiFiAddress": "00:00:00:00:00:00", "UniqueDeviceID": "00008140-MOCK",
				"DevicePublicKey": pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&p.key.PublicKey)})}
			if key := plist.String(request, "Key"); key == "" {
				reply["Value"] = values
			} else if values[key] != nil {
				reply["Key"], reply["Value"] = key, values[key]
			} else {
				reply["Error"] = "MissingValue"
			}
		case "Pair":
			if p.TrustAfter > 0 {
				p.TrustAfter--
				reply["Error"] = "PairingDialogResponsePending"
			} else {
				reply["EscrowBag"] = []byte("escrow")
			}
		case "StartSession":
			known := false
			for _, r := range p.records {
				d, _ := plist.Decode(r)
				known = known || plist.String(d, "HostID") == plist.String(request, "HostID")
			}
			if known {
				reply["SessionID"], reply["EnableSessionSSL"], upgrade = "1", true, true
			} else {
				reply["Error"] = "InvalidHostID"
			}
		case "StartService":
			if trusted {
				reply["Service"], reply["Port"], reply["EnableServiceSSL"] = request["Service"], service, true
			} else {
				reply["Error"] = "SessionInactive"
			}
		}
		p.mu.Unlock()
		out := plist.Encode(reply)
		if _, err := c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(out))), out...)); err != nil {
			return
		}
		if upgrade {
			c, trusted = p.secure(c), true
		}
	}
}

func (p *Phone) afc(raw net.Conn) {
	c := p.secure(raw)
	type handle struct {
		name string
		at   int64
	}
	open, last := map[uint64]*handle{}, uint64(0)
	for {
		var h [40]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint64(h[8:])-40)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		answer := func(op uint64, head, payload []byte) bool {
			binary.LittleEndian.PutUint64(h[8:], uint64(40+len(head)+len(payload)))
			binary.LittleEndian.PutUint64(h[16:], uint64(40+len(head)))
			binary.LittleEndian.PutUint64(h[32:], op)
			_, err := c.Write(append(append(append([]byte{}, h[:]...), head...), payload...))
			return err == nil
		}
		status := func(code uint64) bool { return answer(1, binary.LittleEndian.AppendUint64(nil, code), nil) }
		name := func(b []byte) string { return strings.Trim(strings.TrimRight(string(b), "\x00"), "/") }
		ok := true
		switch op := binary.LittleEndian.Uint64(h[32:]); op {
		case 0x03:
			p.mu.Lock()
			children, found := p.dirs[name(body)]
			names := []string{".", ".."}
			for n := range children {
				names = append(names, n)
			}
			p.mu.Unlock()
			sort.Strings(names)
			if !found {
				ok = status(8)
			} else {
				ok = answer(2, nil, []byte(strings.Join(names, "\x00")+"\x00"))
			}
		case 0x0a:
			p.mu.Lock()
			f, isDir := p.files[name(body)], p.dirs[name(body)] != nil
			p.mu.Unlock()
			switch {
			case f != nil:
				ok = answer(2, nil, []byte(fmt.Sprintf("st_size\x00%d\x00st_blocks\x001\x00st_nlink\x001\x00st_ifmt\x00S_IFREG\x00st_mtime\x00%d\x00st_birthtime\x00%d\x00", f.Size, f.Mod.UnixNano(), f.Mod.UnixNano())))
			case isDir:
				ok = answer(2, nil, []byte("st_size\x0064\x00st_blocks\x000\x00st_nlink\x002\x00st_ifmt\x00S_IFDIR\x00st_mtime\x000\x00st_birthtime\x000\x00"))
			default:
				ok = status(8)
			}
		case 0x0d:
			n := name(body[8:])
			p.mu.Lock()
			f := p.files[n]
			p.Opened[n]++
			p.mu.Unlock()
			if mode := binary.LittleEndian.Uint64(body); mode != 1 {
				panic("mock: the app tried to open a file for writing")
			}
			if f == nil {
				ok = status(8)
			} else {
				last++
				open[last] = &handle{name: n}
				ok = answer(0x0e, binary.LittleEndian.AppendUint64(nil, last), nil)
			}
		case 0x0f:
			f := open[binary.LittleEndian.Uint64(body)]
			want := int64(binary.LittleEndian.Uint64(body[8:]))
			p.mu.Lock()
			file := *p.files[f.name]
			before := p.sent
			n := max(0, min(want, file.Size-file.Short-f.at))
			p.sent += n
			cut := p.CutAfter > 0 && p.sent > p.CutAfter
			stall := p.StallAfter > 0 && p.sent > p.StallAfter
			if cut {
				p.CutAfter = 0
			}
			if stall {
				p.StallAfter = 0
			}
			speed := p.BytesPerSec
			p.mu.Unlock()
			_ = before
			if cut {
				p.Unplug()
				return
			}
			if stall {
				io.Copy(io.Discard, c)
				return
			}
			if speed > 0 {
				time.Sleep(time.Duration(float64(n) / float64(speed) * float64(time.Second)))
			}
			if file.Error {
				ok = status(20)
				break
			}
			data := file.Data
			if data == nil {
				data = Content(f.name, file.Size)
			}
			ok = answer(2, nil, data[f.at:f.at+n])
			f.at += n
		case 0x14:
			delete(open, binary.LittleEndian.Uint64(body))
			ok = status(0)
		default:
			panic(fmt.Sprintf("mock: the app used operation %#x, which can change the phone", op))
		}
		if !ok {
			return
		}
	}
}
