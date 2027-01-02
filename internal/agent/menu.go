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
	idle func() bool // nothing is on the monitor, so something can be chosen
	vms  func() bool // VMs run, and may be in the background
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

	// With a hidden start, the text stays away until somebody presses F12.
	reveal  bool
	offline time.Time   // since when the server doesn't answer
	lone    time.Time   // since when nothing runs here
	asked   func() bool // somebody switched from the VM to the text
	working func() bool // a job or an installation runs, so nobody should turn the PC off
	status  bool        // what these said last
	works   bool
	begun   bool // the first picture is there
	behind  bool // what vms said last

	sign    *signIn // for a remote terminal, in place of the menu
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
	m.offline = time.Time{}
}

const (
	keyF12Text  = "\033[24~" // what Linux makes of the key
	hideTrouble = 45 * time.Second
	hideAlone   = time.Minute
)

// hidden tells whether the screen stays empty now. The caller holds m.mu.
func (m *monitor) hidden(now time.Time) bool {
	if ownScreen().ShowStart || m.reveal || m.sign != nil || m.status {
		return false
	}
	if m.shown && !m.menu.Hidden {
		return false
	}
	return m.offline.IsZero() || now.Sub(m.offline) < hideTrouble // a PC that stays black would be worse
}

// splash tells whether the administrator's picture may be there.
func (m *monitor) splash() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !ownScreen().ShowStart && !m.works && m.hidden(time.Now())
}

// f12 takes that key out of what was typed, and shows or hides the text. The
// countdown goes on until the menu is there to see.
func (m *monitor) f12(b string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ownScreen().ShowStart || m.sign != nil {
		return b
	}
	was := m.hidden(time.Now())
	if n := strings.Count(b, keyF12Text); n%2 == 1 && (was || m.reveal) {
		m.reveal = was
		if was {
			m.until = time.Time{}
		}
	}
	if was {
		return "" // nobody sees what it would do
	}
	return strings.ReplaceAll(b, keyF12Text, "")
}

// setSign shows the page to sign in to a remote terminal, or with nil the menu again.
func (m *monitor) setSign(s *signIn) {
	m.mu.Lock()
	m.sign, m.picked = s, ""
	m.mu.Unlock()
	m.rearrange()
}

// rearrange is for when a terminal starts or ends to use the monitor.
func (m *monitor) rearrange() {
	if m.arrange != nil {
		m.arrange()
	}
}

// choosing tells whether there is something to do at the client while VMs run
// in the background.
func (m *monitor) choosing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sign != nil || len(m.menu.Entries) > 0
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
	if !idle {
		m.reveal = false
	}
	if m.online {
		m.offline = time.Time{}
	} else if m.offline.IsZero() {
		m.offline = now
	}
	if !idle || m.picked != "" || !m.until.IsZero() {
		m.lone = time.Time{}
	} else if m.lone.IsZero() {
		m.lone = now
	}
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
	if m.hidden(now) {
		if m.works {
			return "\n  This computer is working. Please leave it on.\n"
		}
		// A start picture takes its place. Under that, it would flash when a VM starts.
		if ownScreen().Picture == "" && !m.behind && !m.lone.IsZero() && now.Sub(m.lone) > hideAlone {
			return "\n  This computer is on, but nothing is running.\n  Press F12 for more.\n"
		}
		return ""
	}
	text := m.text
	if m.shown && m.sign != nil { // what is said about VMs only confuses there
		text, _, _ = strings.Cut(text, "\n")
	}
	if ownScreen().ShowStart || m.reveal || !m.shown || m.sign != nil || !m.online {
		b.WriteString("\n  Orchestration client\n  --------------------\n\n  " + strings.ReplaceAll(text, "\n", "\n  ") + "\n")
	}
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
	if s == m.drawn && m.begun || m.path == "" {
		return
	}
	f, err := os.OpenFile(m.path, os.O_WRONLY|unix.O_NOCTTY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	m.drawn, m.begun = s, true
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
		status, works := m.asked != nil && m.asked(), m.working != nil && m.working() // these have locks of their own
		behind := m.vms != nil && m.vms()
		m.mu.Lock()
		m.status, m.works, m.behind = status, works, behind
		m.mu.Unlock()
		idle := m.idle() // takes our lock too
		id := m.tick(time.Now(), idle)
		m.mu.Lock()
		shown := m.shown || !ownScreen().ShowStart && idle // F12 works also without a menu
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
					id = m.keys(m.f12(string(buf[:k])), time.Now())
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
