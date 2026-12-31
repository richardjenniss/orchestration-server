// Package regf reads Windows registry files (hives) without changing them.
package regf

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf16"
)

// Types of registry values.
const (
	String       = 1
	ExpandString = 2
	Binary       = 3
	Dword        = 4
	Qword        = 11
)

const (
	headerSize = 4096
	maxSize    = 1 << 30
	maxKeys    = 1 << 20 // in one list, against damaged files
)

var errDamaged = errors.New("the registry file is damaged")

// Hive is a registry file in memory. A damaged part reads as if it weren't there.
type Hive struct {
	b    []byte // the cells, without the header
	root uint32
}

// Key is one key of the registry. The zero Key has no subkeys and no values.
type Key struct {
	h    *Hive
	cell []byte
}

type Value struct {
	Name string
	Type uint32
	Data []byte
}

func Open(path string) (*Hive, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSize))
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Hive, error) {
	if len(b) < headerSize || string(b[:4]) != "regf" {
		return nil, errors.New("this is not a registry file")
	}
	h := &Hive{b: b[headerSize:], root: binary.LittleEndian.Uint32(b[36:])}
	if h.key(h.root).cell == nil {
		return nil, errDamaged
	}
	return h, nil
}

// cell returns the content of the cell at an offset, or nil.
func (h *Hive) cell(off uint32) []byte {
	if uint64(off)+4 > uint64(len(h.b)) {
		return nil
	}
	n := int64(int32(binary.LittleEndian.Uint32(h.b[off:])))
	if n < 0 { // in use
		n = -n
	}
	if n < 8 || int64(off)+n > int64(len(h.b)) {
		return nil
	}
	return h.b[int64(off)+4 : int64(off)+n]
}

func (h *Hive) key(off uint32) Key {
	c := h.cell(off)
	if len(c) < 76 || string(c[:2]) != "nk" {
		return Key{}
	}
	return Key{h, c}
}

func u16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func u32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

func (h *Hive) Root() Key { return h.key(h.root) }

// Key finds a key by its path, with either case. It is the zero Key when
// there is none.
func (h *Hive) Key(path string) Key {
	k := h.Root()
	for _, p := range strings.Split(path, `\`) {
		k = k.Sub(p)
	}
	return k
}

func (k Key) Exists() bool { return k.cell != nil }

func (k Key) Name() string {
	if k.cell == nil {
		return ""
	}
	return name(k.cell[76:], int(u16(k.cell[72:])), u16(k.cell[2:])&0x20 != 0)
}

// name decodes a name that is stored in Latin-1 or UTF-16.
func name(b []byte, n int, latin bool) string {
	b = b[:min(n, len(b))]
	if !latin {
		return Text(b)
	}
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// Text decodes UTF-16 up to the first zero.
func Text(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		c := u16(b[i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

// Subkeys calls f for each subkey until it returns false.
func (k Key) Subkeys(f func(Key) bool) {
	if k.cell == nil || u32(k.cell[20:]) == 0 {
		return
	}
	left := maxKeys
	k.h.list(u32(k.cell[28:]), 0, &left, f)
}

func (h *Hive) list(off uint32, depth int, left *int, f func(Key) bool) bool {
	c := h.cell(off)
	if len(c) < 4 || depth > 4 {
		return true
	}
	size, sub := 0, false
	switch string(c[:2]) {
	case "lf", "lh":
		size = 8
	case "li":
		size = 4
	case "ri":
		size, sub = 4, true
	default:
		return true
	}
	n := int(u16(c[2:]))
	for i := 0; i < n && 4+i*size+4 <= len(c); i++ {
		if *left--; *left < 0 {
			return false
		}
		o := u32(c[4+i*size:])
		if sub {
			if !h.list(o, depth+1, left, f) {
				return false
			}
		} else if s := h.key(o); s.cell != nil && !f(s) {
			return false
		}
	}
	return true
}

func (k Key) Sub(name string) (found Key) {
	k.Subkeys(func(s Key) bool {
		if strings.EqualFold(s.Name(), name) {
			found = s
			return false
		}
		return true
	})
	return found
}

// Value finds a value by its name, with either case.
func (k Key) Value(want string) (Value, bool) {
	if k.cell == nil {
		return Value{}, false
	}
	n := min(int(u32(k.cell[36:])), maxKeys)
	l := k.h.cell(u32(k.cell[40:]))
	for i := 0; i < n && i*4+4 <= len(l); i++ {
		c := k.h.cell(u32(l[i*4:]))
		if len(c) < 20 || string(c[:2]) != "vk" {
			continue
		}
		s := name(c[20:], int(u16(c[2:])), u16(c[16:])&1 != 0)
		if strings.EqualFold(s, want) {
			return Value{Name: s, Type: u32(c[12:]), Data: k.h.data(c)}, true
		}
	}
	return Value{}, false
}

// data reads the content of a value cell.
func (h *Hive) data(c []byte) []byte {
	n := u32(c[4:])
	if n&0x80000000 != 0 { // up to four bytes are kept in place of the offset
		return c[8 : 8+min(n&0x7fffffff, 4)]
	}
	d := h.cell(u32(c[8:]))
	const segment = 16344
	if n > segment && len(d) >= 8 && string(d[:2]) == "db" {
		var out []byte
		l := h.cell(u32(d[4:]))
		for i := 0; i < int(u16(d[2:])) && i*4+4 <= len(l); i++ {
			s := h.cell(u32(l[i*4:]))
			out = append(out, s[:min(len(s), segment)]...)
		}
		d = out
	}
	return d[:min(uint64(n), uint64(len(d)))]
}

// Text is a value of a text type, or "".
func (k Key) Text(name string) string {
	v, _ := k.Value(name)
	if v.Type != String && v.Type != ExpandString {
		return ""
	}
	return strings.TrimSpace(Text(v.Data))
}

// Number is a value of a number type.
func (k Key) Number(name string) (uint64, bool) {
	v, _ := k.Value(name)
	switch {
	case v.Type == Dword && len(v.Data) >= 4:
		return uint64(u32(v.Data)), true
	case v.Type == Qword && len(v.Data) >= 8:
		return binary.LittleEndian.Uint64(v.Data), true
	}
	return 0, false
}
