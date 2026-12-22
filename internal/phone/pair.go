package phone

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"rollcall/internal/plist"
)

func pemBlock(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]))
}

// newRecord creates the certificates that phone and computer use from now on.
func newRecord(devicePublicKey []byte, systemID string) (plist.Dict, error) {
	block, _ := pem.Decode(devicePublicKey)
	if block == nil {
		return nil, errors.New("phone: unreadable public key")
	}
	var deviceKey any
	deviceKey, err := x509.ParsePKCS1PublicKey(block.Bytes)
	if err != nil {
		if deviceKey, err = x509.ParsePKIXPublicKey(block.Bytes); err != nil {
			return nil, err
		}
	}
	rootKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	template := func(ca bool, public any) *x509.Certificate {
		der, _ := x509.MarshalPKIXPublicKey(public)
		id := sha256.Sum256(der)
		t := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
			BasicConstraintsValid: true, IsCA: ca, SubjectKeyId: id[:20], SignatureAlgorithm: x509.SHA256WithRSA}
		if !ca {
			t.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
		}
		return t
	}
	root := template(true, &rootKey.PublicKey)
	certs := map[string][]byte{}
	for name, key := range map[string]any{"RootCertificate": &rootKey.PublicKey, "HostCertificate": &hostKey.PublicKey, "DeviceCertificate": deviceKey} {
		der, err := x509.CreateCertificate(rand.Reader, template(name == "RootCertificate", key), root, key, rootKey)
		if err != nil {
			return nil, err
		}
		certs[name] = pemBlock("CERTIFICATE", der)
	}
	return plist.Dict{
		"RootCertificate": certs["RootCertificate"], "HostCertificate": certs["HostCertificate"], "DeviceCertificate": certs["DeviceCertificate"],
		"RootPrivateKey": pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rootKey)),
		"HostPrivateKey": pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(hostKey)),
		"HostID":         newID(), "SystemBUID": systemID,
	}, nil
}

// waiting keeps the certificates of an unanswered question, so that asking
// again a second later is the same question and not a new one.
var waiting = struct {
	sync.Mutex
	records map[string]plist.Dict
}{records: map[string]plist.Dict{}}

// pair puts the "Trust This Computer?" question on the phone's screen.
func (p *Phone) pair() error {
	reply, err := muxCall(plist.Dict{"MessageType": "ReadBUID"})
	if err != nil {
		return err
	}
	c, err := p.connect(lockdownPort)
	if err != nil {
		return err
	}
	defer c.Close()
	l := &lockdown{c}
	key, _ := l.value("DevicePublicKey").([]byte)
	mac, _ := l.value("WiFiAddress").(string)
	waiting.Lock()
	defer waiting.Unlock()
	record := waiting.records[p.UDID]
	if record == nil {
		if record, err = newRecord(key, plist.String(reply, "BUID")); err != nil {
			return err
		}
		waiting.records[p.UDID] = record
	}
	request := plist.Dict{}
	for _, name := range []string{"RootCertificate", "HostCertificate", "DeviceCertificate", "HostID", "SystemBUID"} {
		request[name] = record[name]
	}
	answer, err := l.call(plist.Dict{"Request": "Pair", "PairRecord": request, "PairingOptions": plist.Dict{"ExtendedPairingErrors": true}})
	if err != nil {
		if !errors.Is(err, ErrTrust) {
			delete(waiting.records, p.UDID)
		}
		return err
	}
	delete(waiting.records, p.UDID)
	record["EscrowBag"], record["WiFiMACAddress"] = plist.Bytes(answer, "EscrowBag"), mac
	saved, err := muxCall(plist.Dict{"MessageType": "SavePairRecord", "PairRecordID": p.UDID, "DeviceID": p.id, "PairRecordData": plist.Encode(record)})
	if err != nil {
		return err
	}
	if plist.Int(saved, "Number") != 0 {
		return errors.New("phone: could not save the pairing")
	}
	p.record = record
	return nil
}
