package keyboard

import (
	"slices"
	"testing"
)

func TestLayouts(t *testing.T) {
	for _, l := range layouts {
		want := 0
		if l.ID == "it" {
			want = 2 // ` and ~ are not on Italian keyboards on Windows
		}
		n := 0
		for r := rune(32); r < 127; r++ {
			s := l.Strokes(r)
			if s == nil {
				n++
			}
			for _, x := range s {
				if Number(x.Key) == 0 {
					t.Errorf("%s: key %s has no number", l.ID, x.Key)
				}
			}
		}
		if n != want {
			t.Errorf("%s can't type %d ASCII characters", l.ID, n)
		}
	}
}

func TestStrokes(t *testing.T) {
	for _, c := range []struct {
		layout string
		r      rune
		want   []Stroke
	}{
		{"", '@', []Stroke{{"Digit2", true, false}}},
		{"", '\n', []Stroke{{Key: "Enter"}}},
		{"", 'é', nil},
		{"", '\u0301', nil},
		{"gb", '@', []Stroke{{"Quote", true, false}}},
		{"de", '@', []Stroke{{"KeyQ", false, true}}},
		{"de", 'z', []Stroke{{Key: "KeyY"}}},
		{"de", '^', []Stroke{{Key: "Backquote"}, {Key: "Space"}}},
		{"de", 'é', []Stroke{{Key: "Equal"}, {Key: "KeyE"}}},
		{"fr", '1', []Stroke{{"Digit1", true, false}}},
		{"es", '{', []Stroke{{"Quote", false, true}}},
		{"fr", 'ê', []Stroke{{Key: "BracketLeft"}, {Key: "KeyE"}}},
	} {
		if got := Get(c.layout).Strokes(c.r); !slices.Equal(got, c.want) {
			t.Errorf("%s %q: %v, want %v", c.layout, c.r, got, c.want)
		}
	}
	if Get("xx") != nil {
		t.Error("unknown layout")
	}
	if m := Get("us").Missing("aé€é"); string(m) != "é€" {
		t.Errorf("%q", m)
	}
	if s := Clean("a\r\nb\x00\u00a0c\ufeff"); s != "a\nb c" {
		t.Errorf("%q", s)
	}
}

func TestNumbersAgree(t *testing.T) {
	// Linux and QEMU number the main block alike, except for the Brazilian key.
	for name, n := range numbers {
		if n < 84 && EvdevNumber(n) != n {
			t.Errorf("%s: %d", name, n)
		}
	}
	if EvdevNumber(103) != 0xc8 || EvdevNumber(300) != 0 {
		t.Error("extended keys")
	}
}
