// Package plist reads and writes the few property-list types Apple's USB
// services use: dictionaries, arrays, strings, integers, booleans and data.
package plist

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

type Dict = map[string]any

var errFormat = errors.New("plist: unexpected format")

func String(d Dict, key string) string { s, _ := d[key].(string); return s }
func Bytes(d Dict, key string) []byte  { b, _ := d[key].([]byte); return b }
func Bool(d Dict, key string) bool     { b, _ := d[key].(bool); return b }
func Int(d Dict, key string) int64     { n, _ := d[key].(int64); return n }

func Encode(v any) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" + `<plist version="1.0">`)
	encode(&b, v)
	b.WriteString("</plist>\n")
	return b.Bytes()
}

func encode(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case Dict:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("<dict>")
		for _, k := range keys {
			b.WriteString("<key>")
			xml.EscapeText(b, []byte(k))
			b.WriteString("</key>")
			encode(b, x[k])
		}
		b.WriteString("</dict>")
	case []any:
		b.WriteString("<array>")
		for _, item := range x {
			encode(b, item)
		}
		b.WriteString("</array>")
	case string:
		b.WriteString("<string>")
		xml.EscapeText(b, []byte(x))
		b.WriteString("</string>")
	case []byte:
		b.WriteString("<data>" + base64.StdEncoding.EncodeToString(x) + "</data>")
	case bool:
		fmt.Fprintf(b, "<%t/>", x)
	case int:
		fmt.Fprintf(b, "<integer>%d</integer>", x)
	case int64:
		fmt.Fprintf(b, "<integer>%d</integer>", x)
	default:
		panic(fmt.Sprintf("plist: cannot encode %T", v))
	}
}

// Decode accepts XML and binary property lists whose root is a dictionary.
func Decode(data []byte) (Dict, error) {
	var v any
	var err error
	if bytes.HasPrefix(data, []byte("bplist00")) {
		v, err = decodeBinary(data)
	} else {
		v, err = decodeXML(data)
	}
	if err != nil {
		return nil, err
	}
	d, ok := v.(Dict)
	if !ok {
		return nil, errFormat
	}
	return d, nil
}

func decodeXML(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if s, ok := t.(xml.StartElement); ok && s.Name.Local != "plist" {
			return element(dec, s, 0)
		}
	}
}

func element(dec *xml.Decoder, start xml.StartElement, depth int) (any, error) {
	if depth > 32 {
		return nil, errFormat
	}
	switch start.Name.Local {
	case "dict", "array":
		d, list, key := Dict{}, []any{}, ""
		for {
			t, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch e := t.(type) {
			case xml.EndElement:
				if start.Name.Local == "dict" {
					return d, nil
				}
				return list, nil
			case xml.StartElement:
				v, err := element(dec, e, depth+1)
				if err != nil {
					return nil, err
				}
				if e.Name.Local == "key" && start.Name.Local == "dict" {
					key, _ = v.(string)
				} else if start.Name.Local == "dict" {
					d[key] = v
				} else {
					list = append(list, v)
				}
			}
		}
	}
	var text string
	if err := dec.DecodeElement(&text, &start); err != nil {
		return nil, err
	}
	switch start.Name.Local {
	case "true", "false":
		return start.Name.Local == "true", nil
	case "integer":
		text = strings.TrimSpace(text)
		n, err := strconv.ParseInt(text, 0, 64)
		if err != nil {
			u, uerr := strconv.ParseUint(text, 0, 64)
			return int64(u), uerr
		}
		return n, nil
	case "real":
		return strconv.ParseFloat(strings.TrimSpace(text), 64)
	case "data":
		clean := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
				return -1
			}
			return r
		}, text)
		return base64.StdEncoding.DecodeString(clean)
	}
	return text, nil
}

func decodeBinary(data []byte) (v any, err error) {
	defer func() {
		if recover() != nil { // out-of-range offsets in a damaged file
			v, err = nil, errFormat
		}
	}()
	if len(data) < 40 {
		return nil, io.ErrUnexpectedEOF
	}
	t := data[len(data)-32:]
	b := binaryReader{data: data, offsetSize: int(t[6]), refSize: int(t[7]),
		count: int(binary.BigEndian.Uint64(t[8:])), table: int(binary.BigEndian.Uint64(t[24:]))}
	return b.object(int(binary.BigEndian.Uint64(t[16:])), 0), nil
}

type binaryReader struct {
	data                              []byte
	offsetSize, refSize, count, table int
}

func (b binaryReader) uint(at, size int) int64 {
	var n uint64
	for _, c := range b.data[at : at+size] {
		n = n<<8 | uint64(c)
	}
	return int64(n)
}

func (b binaryReader) object(ref, depth int) any {
	if ref >= b.count || depth > 32 {
		panic(errFormat)
	}
	at := int(b.uint(b.table+ref*b.offsetSize, b.offsetSize))
	kind, n := b.data[at]>>4, int(b.data[at]&0xf)
	at++
	if n == 0xf && kind >= 4 {
		size := 1 << (b.data[at] & 0xf)
		n = int(b.uint(at+1, size))
		at += 1 + size
	}
	switch kind {
	case 0:
		return n == 9
	case 1:
		return b.uint(at, 1<<n)
	case 2:
		if n == 2 {
			return float64(math.Float32frombits(uint32(b.uint(at, 4))))
		}
		return math.Float64frombits(uint64(b.uint(at, 8)))
	case 4:
		return append([]byte{}, b.data[at:at+n]...)
	case 5:
		return string(b.data[at : at+n])
	case 6:
		units := make([]uint16, n)
		for i := range units {
			units[i] = uint16(b.uint(at+2*i, 2))
		}
		return string(utf16.Decode(units))
	case 0xa:
		list := make([]any, n)
		for i := range list {
			list[i] = b.object(int(b.uint(at+i*b.refSize, b.refSize)), depth+1)
		}
		return list
	case 0xd:
		d := Dict{}
		for i := 0; i < n; i++ {
			key, _ := b.object(int(b.uint(at+i*b.refSize, b.refSize)), depth+1).(string)
			d[key] = b.object(int(b.uint(at+(n+i)*b.refSize, b.refSize)), depth+1)
		}
		return d
	}
	return nil
}
