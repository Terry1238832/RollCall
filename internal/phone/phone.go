// Package phone finds an iPhone on USB and opens its file service. It talks to
// the USB service that Apple installs on Windows ("Apple Devices" or iTunes).
//
// The protocol follows the open-source go-ios and pymobiledevice3 projects.
package phone

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"rollcall/internal/afc"
	"rollcall/internal/plist"
)

var (
	ErrNoDriver = errors.New("phone: apple usb service not reachable")
	ErrNoPhone  = errors.New("phone: nothing on usb")
	ErrTrust    = errors.New("phone: waiting for trust")
	ErrLocked   = errors.New("phone: locked")
	ErrDenied   = errors.New("phone: trust was refused")
)

const (
	lockdownPort = 62078
	callTimeout  = 20 * time.Second
	maxMessage   = 16 << 20
	program      = "RollCall"
)

type Phone struct {
	id     int64
	UDID   string
	Name   string
	Model  string
	IOS    string
	record plist.Dict
}

// ---- Apple's USB service on this computer ----

type mux struct {
	c   net.Conn
	tag uint32
}

func dialMux() (*mux, error) {
	address := os.Getenv("USBMUXD_SOCKET_ADDRESS") // only used by the tests and the demo
	if address == "" {
		address = "127.0.0.1:27015"
	}
	network := "tcp"
	if strings.HasPrefix(address, "/") {
		network = "unix"
	}
	c, err := net.DialTimeout(network, address, 3*time.Second)
	if err != nil {
		return nil, ErrNoDriver
	}
	c.SetDeadline(time.Now().Add(callTimeout))
	return &mux{c: c}, nil
}

func (m *mux) call(request plist.Dict) (plist.Dict, error) {
	m.tag++
	request["ProgName"], request["ClientVersionString"], request["kLibUSBMuxVersion"] = program, program, 3
	body := plist.Encode(request)
	head := make([]byte, 16)
	for i, v := range []uint32{uint32(16 + len(body)), 1, 8, m.tag} {
		binary.LittleEndian.PutUint32(head[4*i:], v)
	}
	if _, err := m.c.Write(append(head, body...)); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(m.c, head); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(head)
	if n < 16 || n > maxMessage {
		return nil, errors.New("phone: malformed usb service reply")
	}
	reply := make([]byte, n-16)
	if _, err := io.ReadFull(m.c, reply); err != nil {
		return nil, err
	}
	return plist.Decode(reply)
}

func muxCall(request plist.Dict) (plist.Dict, error) {
	m, err := dialMux()
	if err != nil {
		return nil, err
	}
	defer m.c.Close()
	return m.call(request)
}

// connect opens a raw connection to a port on the phone.
func (p *Phone) connect(port int64) (net.Conn, error) {
	m, err := dialMux()
	if err != nil {
		return nil, err
	}
	swapped := (port&0xff)<<8 | port>>8
	reply, err := m.call(plist.Dict{"MessageType": "Connect", "DeviceID": p.id, "PortNumber": swapped})
	if err == nil && plist.Int(reply, "Number") != 0 {
		err = fmt.Errorf("phone: connect refused (%d)", plist.Int(reply, "Number"))
	}
	if err != nil {
		m.c.Close()
		return nil, err
	}
	return m.c, nil
}

// Find returns the phone on the cable. wanted is a UDID to insist on, or "".
func Find(wanted string) (*Phone, error) {
	reply, err := muxCall(plist.Dict{"MessageType": "ListDevices"})
	if err != nil {
		return nil, ErrNoDriver
	}
	list, _ := reply["DeviceList"].([]any)
	for _, item := range list {
		entry, _ := item.(plist.Dict)
		props, _ := entry["Properties"].(plist.Dict)
		udid := plist.String(props, "SerialNumber")
		if udid == "" || plist.String(props, "ConnectionType") == "Network" || (wanted != "" && udid != wanted) {
			continue
		}
		return &Phone{id: plist.Int(entry, "DeviceID"), UDID: udid}, nil
	}
	return nil, ErrNoPhone
}

// ---- the phone's own control service ----

type lockdown struct{ c net.Conn }

func (l *lockdown) call(request plist.Dict) (plist.Dict, error) {
	request["Label"], request["ProtocolVersion"] = program, "2"
	body := plist.Encode(request)
	out := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	l.c.SetDeadline(time.Now().Add(callTimeout))
	if _, err := l.c.Write(append(out, body...)); err != nil {
		return nil, err
	}
	var head [4]byte
	if _, err := io.ReadFull(l.c, head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n > maxMessage {
		return nil, errors.New("phone: malformed control reply")
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(l.c, data); err != nil {
		return nil, err
	}
	reply, err := plist.Decode(data)
	if err != nil {
		return nil, err
	}
	switch text := plist.String(reply, "Error"); text {
	case "":
		return reply, nil
	case "PasswordProtected":
		return nil, ErrLocked
	case "PairingDialogResponsePending":
		return nil, ErrTrust
	case "UserDeniedPairing":
		return nil, ErrDenied
	default:
		return nil, lockdownError(text)
	}
}

type lockdownError string

func (e lockdownError) Error() string { return "phone: " + string(e) }

func (l *lockdown) value(key string) any {
	reply, err := l.call(plist.Dict{"Request": "GetValue", "Key": key})
	if err != nil {
		return nil
	}
	return reply["Value"]
}

func (p *Phone) secure(c net.Conn) (net.Conn, error) {
	cert, err := tls.X509KeyPair(plist.Bytes(p.record, "HostCertificate"), plist.Bytes(p.record, "HostPrivateKey"))
	if err != nil {
		return nil, err
	}
	// The phone presents a self-signed certificate from pairing, over the USB cable.
	t := tls.Client(c, &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{cert}})
	c.SetDeadline(time.Now().Add(callTimeout))
	if err := t.Handshake(); err != nil {
		return nil, err
	}
	return t, nil
}

func (p *Phone) session() (*lockdown, error) {
	c, err := p.connect(lockdownPort)
	if err != nil {
		return nil, err
	}
	l := &lockdown{c}
	reply, err := l.call(plist.Dict{"Request": "StartSession",
		"HostID": plist.String(p.record, "HostID"), "SystemBUID": plist.String(p.record, "SystemBUID")})
	if err == nil && plist.Bool(reply, "EnableSessionSSL") {
		l.c, err = p.secure(c)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return l, nil
}

func (p *Phone) readRecord() bool {
	reply, err := muxCall(plist.Dict{"MessageType": "ReadPairRecord", "PairRecordID": p.UDID})
	if err != nil {
		return false
	}
	record, err := plist.Decode(plist.Bytes(reply, "PairRecordData"))
	if err != nil || plist.String(record, "HostID") == "" {
		return false
	}
	p.record = record
	return true
}

// Prepare makes sure the phone trusts this computer, then reads its name.
// While the question is still on the phone's screen it returns ErrTrust.
func (p *Phone) Prepare() error {
	if !p.readRecord() {
		if err := p.pair(); err != nil {
			return err
		}
	}
	l, err := p.session()
	var refused lockdownError
	if errors.As(err, &refused) && (refused == "InvalidHostID" || refused == "InvalidPairRecord") {
		// The phone was reset or told to forget this computer: ask again.
		if err := p.pair(); err != nil {
			return err
		}
		l, err = p.session()
	}
	if err != nil {
		return err
	}
	defer l.c.Close()
	p.Name, _ = l.value("DeviceName").(string)
	p.Model, _ = l.value("ProductType").(string)
	p.IOS, _ = l.value("ProductVersion").(string)
	if p.Name == "" {
		p.Name = "iPhone"
	}
	return nil
}

// Dial opens one more connection to the phone's file service.
func (p *Phone) Dial() (*afc.Conn, error) {
	l, err := p.session()
	if err != nil {
		return nil, err
	}
	reply, err := l.call(plist.Dict{"Request": "StartService", "Service": "com.apple.afc"})
	l.c.Close()
	if err != nil {
		return nil, err
	}
	c, err := p.connect(plist.Int(reply, "Port"))
	if err != nil {
		return nil, err
	}
	if plist.Bool(reply, "EnableServiceSSL") {
		secured, err := p.secure(c)
		if err != nil {
			c.Close()
			return nil, err
		}
		c = secured
	}
	return afc.New(c), nil
}
