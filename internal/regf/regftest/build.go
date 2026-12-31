// Package regftest builds small registry files for tests.
package regftest

import (
	"encoding/binary"
	"unicode/utf16"
)

// Key is a key to write. A value is a string, a uint32 or a []byte.
type Key struct {
	Name   string
	Values map[string]any
	Keys   []Key
}

type builder struct{ b []byte }

var le = binary.LittleEndian

func (w *builder) cell(c []byte) uint32 {
	n := (len(c) + 4 + 7) &^ 7
	off := uint32(len(w.b))
	w.b = le.AppendUint32(w.b, uint32(-int32(n)))
	w.b = append(w.b, c...)
	w.b = append(w.b, make([]byte, n-4-len(c))...)
	return off
}

func text(s string) (b []byte) {
	for _, u := range append(utf16.Encode([]rune(s)), 0) {
		b = le.AppendUint16(b, u)
	}
	return b
}

func (w *builder) value(name string, v any) uint32 {
	var kind uint32
	var data []byte
	switch x := v.(type) {
	case string:
		kind, data = 1, text(x)
	case []byte:
		kind, data = 3, x
	case uint32:
		kind, data = 4, le.AppendUint32(nil, x)
	}
	c := make([]byte, 20, 20+len(name))
	copy(c, "vk")
	le.PutUint16(c[2:], uint16(len(name)))
	le.PutUint32(c[4:], uint32(len(data)))
	if len(data) <= 4 {
		le.PutUint32(c[4:], uint32(len(data))|0x80000000)
		copy(c[8:], data)
	} else {
		le.PutUint32(c[8:], w.cell(data))
	}
	le.PutUint32(c[12:], kind)
	le.PutUint16(c[16:], 1)
	return w.cell(append(c, name...))
}

func (w *builder) key(k Key) uint32 {
	c := make([]byte, 76, 76+len(k.Name))
	copy(c, "nk")
	le.PutUint16(c[2:], 0x20)
	if len(k.Keys) > 0 {
		l := append([]byte("lf"), 0, 0)
		le.PutUint16(l[2:], uint16(len(k.Keys)))
		for _, s := range k.Keys {
			l = le.AppendUint32(l, w.key(s))
			l = append(l, 0, 0, 0, 0)
		}
		le.PutUint32(c[20:], uint32(len(k.Keys)))
		le.PutUint32(c[28:], w.cell(l))
	}
	if len(k.Values) > 0 {
		var l []byte
		for n, v := range k.Values {
			l = le.AppendUint32(l, w.value(n, v))
		}
		le.PutUint32(c[36:], uint32(len(k.Values)))
		le.PutUint32(c[40:], w.cell(l))
	}
	le.PutUint16(c[72:], uint16(len(k.Name)))
	return w.cell(append(c, k.Name...))
}

// Build returns the content of a hive with this root key.
func Build(root Key) []byte {
	w := &builder{b: make([]byte, 32)} // the header of the first block of cells
	copy(w.b, "hbin")
	off := w.key(root)
	h := make([]byte, 4096)
	copy(h, "regf")
	le.PutUint32(h[36:], off)
	return append(h, w.b...)
}

// Path puts a key below others with these names.
func Path(names []string, leaf Key) Key {
	for i := len(names) - 1; i >= 0; i-- {
		leaf = Key{Name: names[i], Keys: []Key{leaf}}
	}
	return leaf
}
