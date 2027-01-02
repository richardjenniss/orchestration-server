package label

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"time"
)

// The commands are in Brother's "Raster Command Reference PT-E550W/P750W/P710BT".
// Three things are not in there, or easy to miss:
//   - The PT-E550W cuts only when the data is compressed.
//   - The reference says in one place that it does not answer the question for its
//     status, while others use it. So everything here also works without an answer.
//   - Image rows go to the head from the first dot on, which is the highest bit of the first byte.

// Models are the USB numbers of the printers that understand this.
var Models = map[string]string{"04f9:2060": "Brother PT-E550W", "04f9:2062": "Brother PT-P750W", "04f9:20af": "Brother PT-P710BT"}

// Status is what the printer says about itself.
type Status struct {
	Width int // mm, 0 without a tape
	media byte
	err1  byte
	err2  byte
	kind  byte // why it says this
	phase byte
	Light bool // the tape prints light letters, as on a black one
}

const (
	kindReply = iota
	kindDone
	kindError
	kindPhase = 6
)

func parseStatus(b []byte) *Status {
	return &Status{err1: b[8], err2: b[9], Width: int(b[10]), media: b[11], kind: b[18], phase: b[20], Light: b[25] == 1}
}

// Problem is why the printer can't print now.
func (s *Status) Problem() error {
	switch {
	case s.err2&0x10 != 0:
		return errors.New("the cover of the label printer is open")
	case s.err1&0x01 != 0 || s.Width == 0:
		return errors.New("there is no tape in the label printer")
	case s.err1&0x04 != 0:
		return errors.New("the cutter of the label printer is jammed")
	case s.err1&0x08 != 0:
		return errors.New("the batteries of the label printer are almost empty. Connect its power adapter")
	case s.err1&0x40 != 0:
		return errors.New("the label printer has a power adapter with the wrong voltage")
	case s.err2&0x20 != 0:
		return errors.New("the label printer is too hot and has to cool down")
	case s.err2&0x01 != 0 || s.media == 0xff:
		return errors.New("the label printer doesn't accept this tape")
	case s.media == 0x11 || s.media == 0x17:
		return errors.New("there is a heat shrink tube in the label printer. Put a tape in")
	case s.kind == kindError:
		return errors.New("the label printer reports an error")
	}
	return CheckWidth(s.Width)
}

// Printer is an open connection. In gets what the printer sends, and is closed
// when the connection is lost.
type Printer struct {
	Send func([]byte) error
	In   <-chan []byte
	// Patience is how long to wait for one label.
	Patience time.Duration

	buf   []byte
	talks bool // it answers
}

var errLost = errors.New("the connection to the label printer was lost")

const answerTime = 3 * time.Second

// next waits for a message of the printer. It is nil when none comes in time.
func (p *Printer) next(ctx context.Context, wait time.Duration) (*Status, error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		if i := bytes.Index(p.buf, []byte{0x80, 0x20, 'B'}); i >= 0 && len(p.buf) >= i+32 {
			s := parseStatus(p.buf[i : i+32])
			p.buf = p.buf[i+32:]
			return s, nil
		}
		select {
		case b, ok := <-p.In:
			if !ok {
				return nil, errLost
			}
			p.buf = append(p.buf, b...)
		case <-t.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Ask gets the printer's status. It is nil if the printer doesn't answer.
func (p *Printer) Ask(ctx context.Context) (*Status, error) {
	// The zeros end whatever a broken connection left behind.
	if err := p.Send(append(make([]byte, 100), 0x1b, '@', 0x1b, 'i', 'S')); err != nil {
		return nil, err
	}
	for end := time.Now().Add(answerTime); ; {
		s, err := p.next(ctx, time.Until(end))
		if s == nil || err != nil {
			return nil, err
		}
		if s.kind == kindReply {
			p.talks = true
			return s, nil
		}
	}
}

// Print sends the labels one after the other, each cut off. It returns how many
// are printed for sure when something goes wrong.
func (p *Printer) Print(ctx context.Context, labels []*image.Gray, tape int) (int, error) {
	for i, img := range labels {
		if err := p.Send(page(img, tape, i == 0, i == len(labels)-1)); err != nil {
			return i, err
		}
		if !p.talks {
			continue
		}
		if err := p.wait(ctx, i == len(labels)-1); err != nil {
			return i, err
		}
	}
	return len(labels), nil
}

// wait returns when a label is out.
func (p *Printer) wait(ctx context.Context, last bool) error {
	for end := time.Now().Add(p.Patience); ; {
		s, err := p.next(ctx, time.Until(end))
		switch {
		case err != nil:
			return err
		case s == nil:
			return errors.New("the label printer does not say that the label is finished. Look whether it came out before you print it again")
		case s.kind == kindError || s.err1|s.err2 != 0:
			if err := s.Problem(); err != nil {
				return err
			}
			return errors.New("the label printer reports an error")
		case s.kind == kindDone:
			for !last { // it takes the next label when it is back to receiving
				if s, err = p.next(ctx, 5*time.Second); err != nil || s == nil || s.kind == kindPhase && s.phase == 0 {
					return err
				}
			}
			return nil
		}
	}
}

// page is all that the printer needs for one label.
func page(img *image.Gray, tape int, first, last bool) []byte {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	var b bytes.Buffer
	n := byte(1)
	if first {
		b.Write(make([]byte, 100))
		b.WriteString("\x1b@")
		n = 0
	}
	b.WriteString("\x1bia\x01") // raster data follows
	b.Write([]byte{0x1b, 'i', 'z', 0x84, 0, byte(tape), 0})
	binary.Write(&b, binary.LittleEndian, uint32(w))
	b.Write([]byte{n, 0})
	b.WriteString("\x1biM\x40")              // cut by itself
	b.WriteString("\x1biA\x01")              // after every label
	b.WriteString("\x1biK\x08")              // also after the last one
	b.Write([]byte{0x1b, 'i', 'd', feed, 0}) // empty tape before and after
	b.WriteString("M\x02")                   // compressed
	for x := range w {
		line, used := [head / 8]byte{}, false
		for y := range h {
			if img.GrayAt(x, y).Y < 128 {
				at := (head-h)/2 + y
				line[at/8] |= 0x80 >> (at % 8)
				used = true
			}
		}
		if !used {
			b.WriteByte('Z')
			continue
		}
		c := packBits(line[:])
		b.Write([]byte{'G', byte(len(c)), byte(len(c) >> 8)})
		b.Write(c)
	}
	if last {
		b.WriteByte(0x1a)
	} else {
		b.WriteByte(0x0c)
	}
	return b.Bytes()
}

// packBits is the compression of TIFF: a count, then bytes as they are, or a
// negative count and one byte to repeat.
func packBits(in []byte) (out []byte) {
	for i := 0; i < len(in); {
		n := 1
		for i+n < len(in) && in[i+n] == in[i] {
			n++
		}
		if n > 1 {
			out = append(out, byte(1-n), in[i])
			i += n
			continue
		}
		for i+n < len(in) && (i+n+1 >= len(in) || in[i+n] != in[i+n+1]) {
			n++
		}
		out = append(append(out, byte(n-1)), in[i:i+n]...)
		i += n
	}
	return out
}
