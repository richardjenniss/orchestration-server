package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// unlockWindow is how long after a start or restart of the VM a recovery screen
// is expected. Later, nothing that a program in the VM shows can make the agent
// type a key.
const unlockWindow = 10 * time.Minute

// learnKey takes a key that was saved while the VM runs.
func (v *vmManager) learnKey(path, key string) {
	v.mu.Lock()
	cfg, s := v.cfg, v.session
	v.mu.Unlock()
	if cfg == nil {
		return
	}
	for _, d := range disks() {
		if !slices.ContainsFunc(cfg.Disks, func(x proto.VMDisk) bool { return x.Path == d.Path }) {
			continue
		}
		for _, p := range d.Partitions {
			if p.Path == path && p.BitLocker != nil {
				s.Unlock = append([]proto.BitLockerKey{{KeyIDs: p.BitLocker.KeyIDs, Key: key}}, s.Unlock...)
				v.setSession(s)
			}
		}
	}
}

// watchUnlock waits for BitLocker's recovery screen and types the saved key.
func (v *vmManager) watchUnlock(q *qmp) {
	defer guard("recovery screen")
	tried := time.Time{} // the window in which the key was typed. There is one try in each.
	for {
		select {
		case <-q.done:
			return
		case <-time.After(1500 * time.Millisecond):
		}
		v.mu.Lock()
		armed, keys, running := v.armed, v.session.Unlock, v.st.State == proto.VMRunning
		v.mu.Unlock()
		if len(keys) == 0 || !running || time.Now().After(armed) || armed == tried {
			continue
		}
		if k, id := v.recoveryScreen(q, keys); k != nil {
			tried = armed
			v.typeKey(q, k, id)
		}
	}
}

// unlockNow types the key because the administrator asked for it.
func (v *vmManager) unlockNow() error {
	q, err := v.conn()
	if err != nil {
		return err
	}
	v.mu.Lock()
	keys := v.session.Unlock
	v.mu.Unlock()
	if len(keys) == 0 {
		return errors.New("no BitLocker key is saved for the drives of this VM. Enter it under Hardware")
	}
	k, id := v.recoveryScreen(q, keys)
	if k == nil {
		return errors.New("the VM does not show the recovery screen of a drive whose key is saved")
	}
	go v.typeKey(q, k, id)
	return nil
}

func (v *vmManager) recoveryScreen(q *qmp, keys []proto.BitLockerKey) (*proto.BitLockerKey, string) {
	if img := v.capture(q); img != nil {
		return img.recoveryScreen(keys)
	}
	return nil, ""
}

func (p *picture) recoveryScreen(keys []proto.BitLockerKey) (*proto.BitLockerKey, string) {
	lines := p.idLines()
	for i := range keys {
		for _, id := range keys[i].KeyIDs {
			for _, l := range lines {
				if l.shows(strings.ToUpper(id)) {
					return &keys[i], id
				}
			}
		}
	}
	return nil, ""
}

// typeKey types a recovery key and looks whether Windows took it.
func (v *vmManager) typeKey(q *qmp, k *proto.BitLockerKey, id string) error {
	digits := strings.ReplaceAll(k.Key, "-", "")
	ctx, end, err := v.beginTyping(len(digits) + 1)
	if err != nil {
		return err
	}
	set := func(state, msg string) {
		v.mu.Lock()
		v.unlock = &proto.Unlock{State: state, KeyID: id, Error: msg}
		v.mu.Unlock()
		v.notify()
	}
	set(proto.UnlockTyping, "")
	v.mu.Lock()
	screen := v.screen
	v.mu.Unlock()
	if screen != nil { // the recovery screen shows the digits
		screen.setBlank(true)
		defer screen.setBlank(false)
	}
	var strokes []keyboard.Stroke
	for _, c := range digits {
		// Windows takes function keys as digits, with F10 for zero. They are in the
		// same place on every keyboard layout.
		n := int(c - '0')
		if n == 0 {
			n = 10
		}
		strokes = append(strokes, keyboard.Stroke{Key: fmt.Sprintf("F%d", n)})
	}
	strokes = append(strokes, keyboard.Stroke{Key: "Enter"})
	for i := range strokes {
		if err = v.press(ctx, strokes[i:i+1], 60*time.Millisecond); err != nil {
			break
		}
		v.typed(i + 1)
	}
	end()
	if err != nil {
		v.wipeKey()
		set(proto.UnlockFailed, "typing the key was interrupted")
		return err
	}
	// Windows computes for about a second, but for minutes in a VM without
	// hardware virtualization.
	limit := time.Now().Add(30 * time.Second)
	if !hasKVM() {
		limit = time.Now().Add(5 * time.Minute)
	}
	// The screen can be caught half drawn, and the digits are still on it. So it
	// counts as gone only when several pictures in a row don't show it.
	for gone := 0; time.Now().Before(limit); {
		time.Sleep(1500 * time.Millisecond)
		if _, err := v.conn(); err != nil {
			return err
		}
		img := v.capture(q)
		if img == nil {
			continue
		}
		if x, _ := img.recoveryScreen([]proto.BitLockerKey{*k}); x != nil {
			gone = 0
		} else if gone++; gone == 3 {
			set(proto.UnlockDone, "")
			return nil
		}
	}
	v.wipeKey()
	msg := "Windows still shows the recovery screen. The key is not typed again until the VM restarts"
	set(proto.UnlockRefused, msg)
	return errors.New(msg)
}

// wipeKey empties the input field, which otherwise keeps showing the digits.
func (v *vmManager) wipeKey() {
	ctx, end, err := v.beginTyping(60)
	if err != nil {
		return
	}
	defer end()
	v.press(ctx, slices.Repeat([]keyboard.Stroke{{Key: "Backspace"}}, 60), 30*time.Millisecond)
	time.Sleep(time.Second) // until the screen shows it
}

// ---- reading the recovery screen ----

// picture is a screenshot in shades of grey.
type picture struct {
	w, h int
	p    []byte
}

func (v *vmManager) capture(q *qmp) *picture {
	f := v.file("screen.ppm")
	os.WriteFile(f, nil, 0o600)
	defer os.Remove(f)
	if _, err := q.call("screendump", obj{"filename": f}); err != nil {
		return nil
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return nil
	}
	img, err := parsePPM(b)
	if err != nil {
		log.Print("screenshot: ", err)
	}
	return img
}

func parsePPM(b []byte) (*picture, error) {
	r := bytes.NewReader(b)
	br := bufio.NewReader(r)
	var w, h, depth int
	if _, err := fmt.Fscanf(br, "P6\n%d %d\n%d\n", &w, &h, &depth); err != nil || depth != 255 {
		return nil, errors.New("unknown format")
	}
	b = b[len(b)-r.Len()-br.Buffered():]
	if w < 1 || h < 1 || len(b) < w*h*3 {
		return nil, errors.New("incomplete")
	}
	p := &picture{w: w, h: h, p: make([]byte, w*h)}
	for i := range p.p {
		p.p[i] = byte((int(b[i*3])*77 + int(b[i*3+1])*151 + int(b[i*3+2])*28) >> 8)
	}
	return p, nil
}

type glyph struct {
	x0, y0, x1, y1 int // x1 and y1 are inside
}

// background returns the color that the screen has nearly everywhere. Without
// one, it is not a recovery screen.
func (p *picture) background() (byte, bool) {
	var hist [256]int
	for _, c := range p.p {
		hist[c]++
	}
	bg := 0
	for c, n := range hist {
		if n > hist[bg] {
			bg = c
		}
	}
	if hist[bg] < len(p.p)*7/10 {
		return 0, false
	}
	return byte(bg), true
}

// glyphs returns the connected shapes that differ from the background by more
// than the limit. On a recovery screen that is mostly one shape per character.
func (p *picture) glyphs(bg byte, limit int) []glyph {
	ink := make([]bool, len(p.p))
	for i, c := range p.p {
		d := int(c) - int(bg)
		ink[i] = d > limit || d < -limit
	}
	var out []glyph
	var stack []int
	for i := range ink {
		if !ink[i] {
			continue
		}
		g := glyph{p.w, p.h, 0, 0}
		ink[i] = false
		stack = append(stack[:0], i)
		for len(stack) > 0 {
			j := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			x, y := j%p.w, j/p.w
			g.x0, g.x1, g.y0, g.y1 = min(g.x0, x), max(g.x1, x), min(g.y0, y), max(g.y1, y)
			for yy := max(0, y-1); yy <= min(p.h-1, y+1); yy++ {
				for xx := max(0, x-1); xx <= min(p.w-1, x+1); xx++ {
					if k := yy*p.w + xx; ink[k] {
						ink[k] = false
						stack = append(stack, k)
					}
				}
			}
		}
		if h := g.y1 - g.y0 + 1; h <= p.h/8 && g.x1-g.x0 < p.w/8 {
			out = append(out, g)
		}
	}
	return out
}

// idLine is a piece of text that has the form of a key ID: 32 characters of
// the same height with dashes after the 8th, 12th, 16th and 20th.
type idLine struct {
	chars [][]float64 // each scaled to the same small size
}

const (
	idLen        = 36
	charW, charH = 8, 12
)

func isDash(i int) bool { return i == 8 || i == 13 || i == 18 || i == 23 }

// idLines finds them. Windows draws the screen in thin smooth letters or in plain
// ones. With a high limit thin letters fall apart, with a low one neighbors
// touch, so it tries several.
func (p *picture) idLines() []idLine {
	bg, ok := p.background()
	if !ok {
		return nil
	}
	var out []idLine
	for _, limit := range []int{100, 85, 70, 60, 50, 35, 22} {
		out = append(out, p.idLinesAt(bg, limit)...)
	}
	return out
}

func (p *picture) idLinesAt(bg byte, limit int) []idLine {
	var gl []glyph
	for _, g := range p.glyphs(bg, limit) {
		gl = append(gl, p.split(g, bg, limit)...)
	}
	var out []idLine
	slices.SortFunc(gl, func(a, b glyph) int { return cmp.Compare(a.x0, b.x0) })
	for i, first := range gl {
		h := first.y1 - first.y0 + 1
		if h < 7 {
			continue
		}
		tol := max(2, h/6)
		// Everything at the height of the first character, with the pieces of a
		// broken character put together.
		line := []glyph{first}
		for _, g := range gl[i+1:] {
			last := &line[len(line)-1]
			if g.y0 > first.y1 || g.y1 < first.y0 {
				continue
			}
			if g.x0-last.x1 > h {
				break
			}
			if g.x0 <= last.x1 && (g.y1-g.y0+1 < h-tol || last.y1-last.y0+1 < h-tol) {
				last.x1, last.y0, last.y1 = max(last.x1, g.x1), min(last.y0, g.y0), max(last.y1, g.y1)
				continue
			}
			if len(line) == idLen {
				break
			}
			line = append(line, g)
		}
		if len(line) != idLen {
			continue
		}
		var l idLine
		for j, g := range line {
			gh := g.y1 - g.y0 + 1
			if isDash(j) {
				if gh > h/3 || g.x1-g.x0+1 < gh {
					break
				}
			} else if gh < h-tol || gh > h+tol || g.y1 < first.y1-tol || g.y1 > first.y1+tol {
				break
			} else {
				l.chars = append(l.chars, p.sample(g, bg))
			}
		}
		if len(l.chars) == idLen-4 {
			out = append(out, l)
		}
	}
	return out
}

// split cuts a shape that is too wide for one character, such as two zeros that
// touch, at the columns with the least ink.
func (p *picture) split(g glyph, bg byte, limit int) []glyph {
	w, h := g.x1-g.x0+1, g.y1-g.y0+1
	n := int(float64(w)/(float64(h)*0.72) + .5)
	if h < 7 || w*6 < h*7 || n < 2 || n > 6 {
		return []glyph{g}
	}
	var out []glyph
	x0 := g.x0
	for i := 1; i < n; i++ {
		mid, reach := g.x0+w*i/n, max(1, w/n/4)
		cut, least := mid, -1
		for x := mid - reach; x <= mid+reach; x++ {
			ink := 0
			for y := g.y0; y <= g.y1; y++ {
				d := int(p.p[y*p.w+x]) - int(bg)
				ink += max(d, -d)
			}
			if least < 0 || ink < least {
				cut, least = x, ink
			}
		}
		out = append(out, p.trim(glyph{x0, g.y0, cut - 1, g.y1}, bg, limit))
		x0 = cut
	}
	return append(out, p.trim(glyph{x0, g.y0, g.x1, g.y1}, bg, limit))
}

// trim takes empty rows off the top and bottom, which a cut-off dash has.
func (p *picture) trim(g glyph, bg byte, limit int) glyph {
	empty := func(y int) bool {
		for x := g.x0; x <= g.x1; x++ {
			if d := int(p.p[y*p.w+x]) - int(bg); d > limit || d < -limit {
				return false
			}
		}
		return true
	}
	for g.y0 < g.y1 && empty(g.y0) {
		g.y0++
	}
	for g.y1 > g.y0 && empty(g.y1) {
		g.y1--
	}
	return g
}

// sample scales a glyph to charW x charH. A narrow glyph keeps its place in
// the middle of the usual width, so that a 1 doesn't become a block.
func (p *picture) sample(g glyph, bg byte) []float64 {
	h := float64(g.y1 - g.y0 + 1)
	w := max(h*0.75, float64(g.x1-g.x0+1))
	left := float64(g.x0+g.x1+1)/2 - w/2
	at := func(x, y int) float64 {
		if x < g.x0 || x > g.x1 || y < g.y0 || y > g.y1 {
			return 0
		}
		d := float64(p.p[y*p.w+x]) - float64(bg)
		return max(d, -d)
	}
	const sub = 4
	out := make([]float64, charW*charH)
	sum := 0.0
	for y := range charH * sub {
		for x := range charW * sub {
			v := at(int(left+(float64(x)+.5)*w/(charW*sub)), g.y0+int((float64(y)+.5)*h/(charH*sub)))
			out[y/sub*charW+x/sub] += v
			sum = max(sum, out[y/sub*charW+x/sub])
		}
	}
	for i := range out {
		out[i] /= max(sum, 1)
	}
	return out
}

// shows reports whether the line is this key ID. It needs no knowledge of the
// font or language: equal characters of the ID have to look alike in the line,
// and different ones different. Another ID has its repetitions elsewhere.
func (l idLine) shows(id string) bool {
	id = strings.ReplaceAll(id, "-", "")
	if len(id) != len(l.chars) {
		return false
	}
	mean := func(c byte, skip int) []float64 {
		m, n := make([]float64, charW*charH), 0.0
		for i := range l.chars {
			if id[i] == c && i != skip {
				n++
				for j, v := range l.chars[i] {
					m[j] += v
				}
			}
		}
		if n == 0 {
			return nil
		}
		for j := range m {
			m[j] /= n
		}
		return m
	}
	kinds := map[byte]bool{}
	for i := range len(id) {
		kinds[id[i]] = true
	}
	if len(kinds) < 6 { // too little to compare. A real ID has about 14.
		return false
	}
	tested, right := 0, 0
	for i := range l.chars {
		if mean(id[i], i) == nil {
			continue // it is there only once
		}
		tested++
		best, char := 0.0, byte(0)
		for _, c := range []byte("0123456789ABCDEF") {
			m := mean(c, i)
			if m == nil {
				continue
			}
			d := 0.0
			for j, x := range l.chars[i] {
				d += (x - m[j]) * (x - m[j])
			}
			if char == 0 || d < best {
				best, char = d, c
			}
		}
		if char == id[i] {
			right++
		}
	}
	return tested >= 12 && right*10 >= tested*9
}
