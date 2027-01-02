package agent

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// signIn is the page on the client's own monitor where people sign in to a
// remote terminal. The monitor calls it with its lock held.
type signIn struct {
	conn    proto.Terminal
	fields  []*signField
	at      int
	note    string
	next    time.Time // it connects by itself then, zero for never
	busy    string    // what it does now, empty while it waits for somebody
	back    bool      // Esc leads back to the menu
	aside   func()    // disconnects, while somebody has switched from the terminal to this page
	connect func(proto.Terminal)
	leave   func()
}

type signField struct {
	label  string
	value  []rune
	secret bool
	empty  bool // it may stay empty
	set    func(*proto.Terminal, string)
}

func newSignIn(c proto.Terminal) *signIn {
	s := &signIn{conn: c}
	add := func(label, value string, secret bool, set func(*proto.Terminal, string)) {
		s.fields = append(s.fields, &signField{label: label, value: []rune(value), secret: secret, set: set})
	}
	if c.AskHost {
		add("Computer", c.Host, false, func(c *proto.Terminal, v string) { c.Host = v })
	}
	user, password := c.SignIn()
	if user && c.User == "" || password && c.Password == "" {
		add("User name", c.User, false, func(c *proto.Terminal, v string) { c.User = v })
		s.fields[len(s.fields)-1].empty = !user // only some want one
		add("Password", "", true, func(c *proto.Terminal, v string) { c.Password = v })
		if c.Type() == proto.TerminalSPICE && !user {
			s.fields = slices.Delete(s.fields, len(s.fields)-2, len(s.fields)-1)
		}
	}
	if c.AsksSSH() {
		add("SSH user", c.GatewayUser, false, func(c *proto.Terminal, v string) { c.GatewayUser = v })
		add("SSH password", "", true, func(c *proto.Terminal, v string) { c.GatewayPassword = v })
	}
	s.toEmpty()
	return s
}

// toEmpty goes to the first field that has to be filled in.
func (s *signIn) toEmpty() bool {
	for i, f := range s.fields {
		if len(f.value) == 0 && !f.empty {
			s.at = i
			return true
		}
	}
	return false
}

// clear forgets what was typed. Without all, only the password.
func (s *signIn) clear(all bool) {
	fresh := newSignIn(s.conn)
	for i, f := range s.fields {
		if all || f.secret {
			clear(f.value)
			f.value = fresh.fields[i].value
		}
	}
	s.at = 0
	s.toEmpty()
}

func (s *signIn) submit() {
	c := s.conn
	for _, f := range s.fields {
		v := string(f.value)
		if !f.secret {
			v = strings.TrimSpace(v)
		}
		f.set(&c, v)
	}
	s.note, s.next, s.busy = "", time.Time{}, "Connecting, please wait..."
	go s.connect(c)
}

const maxTypedField = 255

func (s *signIn) keys(b string) {
	if s.busy != "" {
		if s.aside != nil && b == "\033" {
			s.aside()
		}
		return
	}
	s.next = time.Time{} // somebody is here
	n := len(s.fields)
	move := func(by int) {
		if n > 0 {
			s.at = (s.at + n + by) % n
		}
	}
	for b != "" {
		size := 1
		switch {
		case strings.HasPrefix(b, "\033[A"), strings.HasPrefix(b, "\033OA"), strings.HasPrefix(b, "\033[Z"):
			move(-1)
			size = 3
		case strings.HasPrefix(b, "\033[B"), strings.HasPrefix(b, "\033OB"):
			move(1)
			size = 3
		case strings.HasPrefix(b, "\033["): // any other special key
			for size = 2; size < len(b) && (b[size] < '@' || b[size] > '~'); size++ {
			}
			size = min(size+1, len(b))
		case b == "\033":
			if s.back {
				s.leave()
				return
			}
			s.clear(true)
		case b[0] == '\t':
			move(1)
		case b[0] == '\r' || b[0] == '\n':
			if s.at < n-1 && len(s.fields[s.at].value) > 0 && len(s.fields[s.at+1].value) == 0 {
				s.at++
			} else if !s.toEmpty() {
				s.submit()
				return
			}
		case n == 0:
		case b[0] == 0x7f || b[0] == '\b':
			if f := s.fields[s.at]; len(f.value) > 0 {
				f.value = f.value[:len(f.value)-1]
			}
		case b[0] == 0x15: // Ctrl+U
			s.fields[s.at].value = nil
		default:
			var r rune
			r, size = utf8.DecodeRuneInString(b)
			if f := s.fields[s.at]; r != utf8.RuneError && unicode.IsPrint(r) && len(f.value) < maxTypedField {
				f.value = append(f.value, r)
			}
		}
		b = b[size:]
	}
}

func (s *signIn) tick(now time.Time) {
	if s.busy == "" && !s.next.IsZero() && !now.Before(s.next) {
		s.submit()
	}
}

func (s *signIn) render(now time.Time) string {
	var b strings.Builder
	b.WriteString("\n  Remote terminal: " + s.conn.Name + "\n")
	if s.aside != nil {
		b.WriteString("\n  Ctrl+Alt+F12 goes back to it. Esc disconnects it.\n")
		return b.String()
	}
	if s.busy != "" {
		b.WriteString("\n  " + s.busy + "\n")
		return b.String()
	}
	const width = 40
	if len(s.fields) > 0 {
		b.WriteString("\n")
	}
	for i, f := range s.fields {
		v := f.value
		if f.secret {
			v = []rune(strings.Repeat("*", len(v)))
		}
		if len(v) > width-1 { // the end, where somebody types
			v = v[len(v)-width+1:]
		}
		cursor := " "
		if i == s.at {
			cursor = "_"
		}
		text := string(v) + cursor + strings.Repeat(" ", width-1-len(v))
		if i == s.at {
			text = "\033[7m" + text + "\033[0m"
		}
		fmt.Fprintf(&b, "  %-12s %s\n", f.label, text)
	}
	b.WriteString("\n  Enter connects.")
	if len(s.fields) > 1 {
		b.WriteString(" Tab goes to the next field.")
	}
	if s.back {
		b.WriteString(" Esc goes back to the menu.")
	}
	b.WriteString("\n")
	if s.note != "" {
		b.WriteString("\n  " + strings.Join(wrap(s.note, 74), "\n  ") + "\n")
	}
	if !s.next.IsZero() {
		fmt.Fprintf(&b, "  It tries again in %d seconds. Any key stops that.\n", int(s.next.Sub(now).Seconds())+1)
	}
	return b.String()
}

func wrap(s string, width int) []string {
	var out []string
	line := ""
	for _, w := range strings.Fields(s) {
		if line != "" && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(w) > width {
			out, line = append(out, line), ""
		}
		line = strings.TrimSpace(line + " " + w)
	}
	return append(out, line)
}

// ---- the keyboard of the text screen ----

// Linux starts with a US keyboard, and a password can't be seen while it is
// typed. So the keys of the chosen layout are given to the kernel first.

type keyEntry struct {
	table, index uint8
	value        uint16
}

// deadKeys are the kernel's numbers of the keys that wait for a letter.
var deadKeys = map[rune]uint16{'\u0300': 0, '\u0301': 1, '\u0302': 2, '\u0303': 3, '\u0308': 4, '\u0327': 5}

func keyEntries(l *keyboard.Layout) []keyEntry {
	const typeLetter, typeDead, noSymbol = 11 << 8, 5 << 8, 0x200
	var out []keyEntry
	for name, chars := range l.Keys {
		for table := range 4 { // alone, Shift, AltGr, both
			v := uint16(noSymbol)
			if table < len(chars) && chars[table] != "" {
				r := []rune(chars[table])[0]
				if d, ok := deadKeys[r]; ok {
					v = typeDead | d
				} else if r < 0x80 && unicode.IsLetter(r) {
					v = typeLetter | uint16(r) // follows Caps Lock
				} else if r < 0x100 {
					v = uint16(r)
				} else if r < 0xf000 {
					v = uint16(r) ^ 0xf000
				}
			}
			n := keyboard.Number(name)
			if name == "IntlRo" {
				n = 89 // the only one with another number in Linux
			}
			out = append(out, keyEntry{uint8(table), uint8(n), v})
		}
	}
	return out
}

func setKeyboard(path, layout string) error {
	l := keyboard.Get(layout)
	if l == nil {
		return fmt.Errorf("unknown keyboard layout %q", layout)
	}
	tty, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	defer tty.Close()
	for _, e := range keyEntries(l) {
		if err := ioctl(tty, kdSetKey, uintptr(unsafe.Pointer(&e))); err != nil {
			return fmt.Errorf("key %d: %w", e.index, err)
		}
	}
	return nil
}

const kdSetKey = 0x4b47 // KDSKBENT
