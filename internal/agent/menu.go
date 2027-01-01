package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// monitor is the text on the client's own screen: the state of the agent and,
// when the server wants one, a menu to choose what this computer runs.
type monitor struct {
	path string
	idle func() bool // nothing runs, so something can be chosen
	pick func(id string) bool

	mu      sync.Mutex
	text    string
	online  bool
	menu    proto.Menu
	sel     int
	until   time.Time // the countdown's end, zero without one
	picked  string    // name of the entry that was chosen
	pickEnd time.Time // when to stop waiting for it
	shown   bool
	drawn   string

	sign    *signIn // for a remote desktop, in place of the menu
	arrange func()  // after that has come or gone, for the containers
}

func (m *monitor) setText(s string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s == m.text {
		return false
	}
	m.text = s
	m.draw(time.Now())
	return true
}

// counting tells whether the menu still decides what starts.
func (m *monitor) counting() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shown && !m.until.IsZero()
}

func (m *monitor) setOnline(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.online = on
}

// setSign shows the page to sign in to a remote desktop, or with nil the menu again.
func (m *monitor) setSign(s *signIn) {
	m.mu.Lock()
	m.sign, m.picked = s, ""
	m.mu.Unlock()
	if m.arrange != nil {
		m.arrange()
	}
}

func (m *monitor) signing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sign != nil
}

// editSign changes the page while it is shown.
func (m *monitor) editSign(f func(*signIn)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sign != nil {
		f(m.sign)
		m.draw(time.Now())
	}
}

func (m *monitor) setMenu(n proto.Menu, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	was := ""
	if m.sel < len(m.menu.Entries) && !(n.Seconds > 0) {
		was = m.menu.Entries[m.sel].ID
	}
	note := m.menu.Note
	m.menu, m.sel = n, 0
	for i, e := range n.Entries {
		if e.ID == n.Default {
			m.sel = i
		}
	}
	for i, e := range n.Entries {
		if e.ID == was {
			m.sel = i
		}
	}
	switch {
	case len(n.Entries) == 0:
		m.until = time.Time{}
	case n.Seconds > 0:
		m.until = now.Add(time.Duration(n.Seconds) * time.Second)
	}
	if n.Note != "" {
		m.picked = ""
	} else if m.picked == "" {
		m.menu.Note = note // still worth reading after a change of the list
	}
}

// keys does what was typed and returns what was chosen with it.
func (m *monitor) keys(b string, now time.Time) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.menu.Entries)
	if m.sign != nil {
		if m.shown {
			m.sign.keys(b)
		}
		return ""
	}
	if !m.shown || m.picked != "" || n == 0 || b == "" {
		return ""
	}
	m.until = time.Time{} // somebody is here
	for b != "" {
		size := 1
		switch {
		case strings.HasPrefix(b, "\033[A"), strings.HasPrefix(b, "\033OA"):
			m.sel, size = (m.sel+n-1)%n, 3
		case strings.HasPrefix(b, "\033[B"), strings.HasPrefix(b, "\033OB"):
			m.sel, size = (m.sel+1)%n, 3
		case strings.HasPrefix(b, "\033["): // any other special key
			for size = 2; size < len(b) && (b[size] < '@' || b[size] > '~'); size++ {
			}
			size = min(size+1, len(b))
		case b[0] >= '1' && b[0] <= '9':
			if i := int(b[0] - '1'); i < n {
				m.sel = i
			}
		case b[0] == '\r' || b[0] == '\n':
			return m.choose(m.sel, now)
		}
		b = b[size:]
	}
	return ""
}

func (m *monitor) choose(i int, now time.Time) string {
	e := m.menu.Entries[i]
	m.picked, m.pickEnd, m.until, m.menu.Note = e.Name, now.Add(2*time.Minute), time.Time{}, ""
	return e.ID
}

// tick brings the screen up to date. It returns what the countdown chose.
func (m *monitor) tick(now time.Time, idle bool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := ""
	if !idle { // whatever was chosen runs now
		m.picked, m.until, m.menu.Note = "", time.Time{}, ""
	}
	if m.picked != "" && now.After(m.pickEnd) {
		m.picked = ""
	}
	if m.sign != nil {
		if m.shown = idle; idle {
			m.until = time.Time{}
			m.sign.tick(now)
		}
		m.draw(now)
		return ""
	}
	m.shown = idle && m.online && len(m.menu.Entries) > 0
	if m.shown && !m.until.IsZero() && !now.Before(m.until) {
		for i, e := range m.menu.Entries {
			if e.ID == m.menu.Default {
				m.sel = i
				id = m.choose(i, now)
			}
		}
		m.until = time.Time{}
	}
	m.draw(now)
	return id
}

func (m *monitor) render(now time.Time) string {
	var b strings.Builder
	text := m.text
	if m.shown && m.sign != nil { // what is said about VMs only confuses there
		text, _, _ = strings.Cut(text, "\n")
	}
	b.WriteString("\n  Orchestration client\n  --------------------\n\n  " + strings.ReplaceAll(text, "\n", "\n  ") + "\n")
	if !m.shown {
		return b.String()
	}
	if m.sign != nil {
		b.WriteString(m.sign.render(now))
		return b.String()
	}
	if m.picked != "" {
		b.WriteString("\n  " + m.picked + ": please wait...\n")
		return b.String()
	}
	b.WriteString("\n  Choose what this computer runs:\n\n")
	// A long list moves with the choice, so that it always fits.
	const most = 12
	from := max(0, min(m.sel-most/2, len(m.menu.Entries)-most))
	for i := from; i < min(from+most, len(m.menu.Entries)); i++ {
		e := m.menu.Entries[i]
		line := "    " + e.Name
		if i < 9 {
			line = fmt.Sprintf(" %d  %s", i+1, e.Name)
		}
		if e.Hint != "" {
			line += "  (" + e.Hint + ")"
		}
		if r := []rune(line); len(r) > 72 {
			line = string(r[:69]) + "..."
		}
		if i == m.sel {
			line = "\033[7m" + line + " \033[0m"
		}
		b.WriteString("  " + line + "\n")
	}
	if len(m.menu.Entries) > most {
		fmt.Fprintf(&b, "      %d entries, use the arrow keys to see all\n", len(m.menu.Entries))
	}
	b.WriteString("\n  Arrow keys or number, then Enter.\n")
	if !m.until.IsZero() {
		fmt.Fprintf(&b, "  The marked one starts in %d seconds. Any key stops the countdown.\n", int(m.until.Sub(now).Seconds())+1)
	}
	if m.menu.Note != "" {
		b.WriteString("\n  " + m.menu.Note + "\n")
	}
	return b.String()
}

func (m *monitor) draw(now time.Time) {
	s := m.render(now)
	if s == m.drawn || m.path == "" {
		return
	}
	f, err := os.OpenFile(m.path, os.O_WRONLY|unix.O_NOCTTY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	m.drawn = s
	// Every line is cleared to its end, which flickers less than clearing all first.
	fmt.Fprintf(f, "\033[?25l\033[H%s\033[J", strings.ReplaceAll(s, "\n", "\033[K\r\n"))
}

// run serves the menu until ctx ends.
func (m *monitor) run(ctx context.Context) {
	defer guard("menu")
	if m.path == "" {
		return
	}
	tty, err := unix.Open(m.path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		log.Print("menu: ", err)
		return
	}
	defer unix.Close(tty)
	old, err := unix.IoctlGetTermios(tty, unix.TCGETS)
	if err != nil {
		log.Print("menu: ", err)
		return
	}
	raw := *old
	raw.Lflag &^= unix.ICANON | unix.ECHO // Ctrl+C and the like stay as they are
	defer unix.IoctlSetTermios(tty, unix.TCSETS, old)
	buf, was := make([]byte, 64), false
	for ctx.Err() == nil {
		id := m.tick(time.Now(), m.idle())
		m.mu.Lock()
		shown := m.shown
		m.mu.Unlock()
		if shown && !was {
			unix.IoctlSetTermios(tty, unix.TCSETS, &raw)
			unix.IoctlSetInt(tty, unix.TCFLSH, unix.TCIFLUSH) // typed into the VM or before the menu was there
		} else if !shown && was {
			unix.IoctlSetTermios(tty, unix.TCSETS, old)
		}
		was = shown
		if shown && id == "" {
			p := []unix.PollFd{{Fd: int32(tty), Events: unix.POLLIN}}
			if n, _ := unix.Poll(p, 250); n > 0 {
				if k, err := unix.Read(tty, buf); err == nil && k > 0 {
					id = m.keys(string(buf[:k]), time.Now())
				} else {
					time.Sleep(250 * time.Millisecond)
				}
			}
		} else if id == "" {
			time.Sleep(250 * time.Millisecond)
		}
		if id != "" && !m.pick(id) {
			m.mu.Lock()
			m.picked, m.menu.Note = "", "The connection to the server was lost. Try again."
			m.mu.Unlock()
		}
	}
}
