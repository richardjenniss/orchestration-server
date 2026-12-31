// Package keyboard knows which keys type a character on a keyboard layout.
// Keys have the names that web browsers use, and those say where the key is,
// not what is printed on it.
package keyboard

import (
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"unicode"
)

//go:embed layouts.json
var raw []byte // made by gen.py

// JSON is what the web interface gets.
func JSON() []byte { return raw }

const Default = "us"

type Layout struct {
	ID   string              `json:"id"`
	Name string              `json:"name"`
	Keys map[string][]string `json:"keys"` // alone, Shift, AltGr, Shift and AltGr

	chars map[rune]Stroke
}

type Stroke struct {
	Key          string
	Shift, AltGr bool
}

var (
	layouts = map[string]*Layout{}
	compose map[string][2]string // a character from a dead key and a letter
)

func init() {
	var in struct {
		Layouts []*Layout            `json:"layouts"`
		Compose map[string][2]string `json:"compose"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		panic(err)
	}
	compose = in.Compose
	for _, l := range in.Layouts {
		l.chars = map[rune]Stroke{' ': {Key: "Space"}, '\n': {Key: "Enter"}, '\t': {Key: "Tab"}}
		var names []string
		for k := range l.Keys {
			names = append(names, k)
		}
		slices.Sort(names)
		for level := range 4 { // the simplest way to type it wins
			for _, k := range names {
				if v := l.Keys[k]; level < len(v) && v[level] != "" {
					if r := []rune(v[level])[0]; l.chars[r].Key == "" {
						l.chars[r] = Stroke{Key: k, Shift: level&1 != 0, AltGr: level&2 != 0}
					}
				}
			}
		}
		layouts[l.ID] = l
	}
}

// Get returns a layout, or nil. An empty name means the default.
func Get(id string) *Layout {
	if id == "" {
		id = Default
	}
	return layouts[id]
}

// Strokes says how to type one character. It is empty when the layout can't.
func (l *Layout) Strokes(r rune) []Stroke {
	if s, ok := l.chars[r]; ok && !unicode.Is(unicode.Mn, r) {
		return []Stroke{s}
	}
	if c, ok := compose[string(r)]; ok {
		dead, ok1 := l.chars[[]rune(c[0])[0]]
		base, ok2 := l.chars[[]rune(c[1])[0]]
		if ok1 && ok2 {
			return []Stroke{dead, base}
		}
	}
	return nil
}

// Clean makes line ends uniform and removes characters that are never typed.
func Clean(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' || r == '\ufeff' {
			return -1
		}
		if r == '\u00a0' {
			return ' '
		}
		return r
	}, strings.ReplaceAll(text, "\r\n", "\n"))
}

// Missing lists the characters of a text that the layout can't type, each once.
func (l *Layout) Missing(text string) []rune {
	var out []rune
	for _, r := range text {
		if !slices.Contains(out, r) && l.Strokes(r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// numbers are QEMU's key numbers: the first scan code set, plus 0x80 for keys
// with the prefix e0. evdevNumber and this agree on the main block.
var numbers = func() map[string]int {
	m := map[string]int{"Minus": 12, "Equal": 13, "Backspace": 14, "Tab": 15, "BracketLeft": 26, "BracketRight": 27, "Enter": 28, "ControlLeft": 29,
		"Semicolon": 39, "Quote": 40, "Backquote": 41, "ShiftLeft": 42, "Backslash": 43, "Comma": 51, "Period": 52, "Slash": 53, "AltLeft": 56,
		"Space": 57, "CapsLock": 58, "IntlBackslash": 86, "IntlRo": 0x73, "AltRight": 0xb8, "Digit0": 11}
	for i := range 9 {
		m["Digit"+string(rune('1'+i))] = 2 + i
	}
	for i := range 10 {
		m["F"+[]string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}[i]] = 59 + i
	}
	for start, row := range map[int]string{16: "QWERTYUIOP", 30: "ASDFGHJKL", 44: "ZXCVBNM"} {
		for i, c := range row {
			m["Key"+string(c)] = start + i
		}
	}
	return m
}()

// Number is QEMU's number of a key.
func Number(key string) int { return numbers[key] }

// extended maps Linux's numbers of the keys outside the main block.
var extended = map[int]int{96: 0x9c, 97: 0x9d, 98: 0xb5, 99: 0x54, 100: 0xb8, 102: 0xc7, 103: 0xc8, 104: 0xc9, 105: 0xcb, 106: 0xcd, 107: 0xcf,
	108: 0xd0, 109: 0xd1, 110: 0xd2, 111: 0xd3, 113: 0xa0, 114: 0xae, 115: 0xb0, 117: 0x59, 119: 0xc6, 121: 0x7e, 125: 0xdb, 126: 0xdc, 127: 0xdd,
	89: 0x73, 90: 0x78, 91: 0x77, 92: 0x79, 93: 0x70, 94: 0x7b, 95: 0x5c, 124: 0x7d, 140: 0xa1, 163: 0x99, 164: 0xa2, 165: 0x90, 166: 0xa4}

// EvdevNumber translates a key code of the Linux input system. 0 means that a
// PC keyboard doesn't have the key.
func EvdevNumber(code int) int {
	if code > 0 && code <= 88 && code != 84 {
		return code
	}
	return extended[code]
}
