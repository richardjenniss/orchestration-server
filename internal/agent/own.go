package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/draw"
	"image/jpeg"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// What this client shows on its own monitor besides VMs: as little as possible,
// so that nobody there notices the system under the VM.

var (
	ownMu  sync.Mutex
	ownNow = proto.OwnScreen{ShowStart: true} // until the boot file or the server says something else
)

func ownScreen() proto.OwnScreen {
	ownMu.Lock()
	defer ownMu.Unlock()
	return ownNow
}

func setOwnScreen(o proto.OwnScreen) {
	ownMu.Lock()
	defer ownMu.Unlock()
	ownNow = o
}

// splash shows the administrator's picture while nothing else is on the monitor.
type splash struct {
	dir   string
	tty   string
	fetch func(ctx context.Context, file string) error
	want  func() bool // nothing else needs the monitor

	name string // of the picture in img
	img  *image.RGBA
}

// load gets the picture that the settings name. It is nil without one.
func (s *splash) load(ctx context.Context, name string) *image.RGBA {
	if name == s.name {
		return s.img
	}
	s.img = nil
	if name == "" {
		s.name = ""
		return nil
	}
	f := filepath.Join(s.dir, "start-picture")
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := s.fetch(dctx, f); err != nil {
		log.Print("start picture: ", err)
		return nil // the next round tries again
	}
	b, err := os.ReadFile(f)
	os.Remove(f)
	s.name = name
	if err != nil {
		return nil
	}
	p, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		log.Print("start picture: ", err)
		return nil
	}
	s.img = image.NewRGBA(image.Rect(0, 0, p.Bounds().Dx(), p.Bounds().Dy()))
	draw.Draw(s.img, s.img.Rect, p, p.Bounds().Min, draw.Src)
	return s.img
}

func (s *splash) run(ctx context.Context) {
	defer guard("start picture")
	for ctx.Err() == nil {
		if s.want() {
			if img := s.load(ctx, ownScreen().Picture); img != nil {
				s.show(ctx, img)
			}
		}
		pause(ctx, time.Second)
	}
}

// show has the picture on the monitor for as long as it is wanted.
func (s *splash) show(ctx context.Context, img *image.RGBA) {
	select { // whatever comes next waits for this in the same way
	case monitorFree <- struct{}{}:
		defer func() { <-monitorFree }()
	default:
		return
	}
	tty, err := os.OpenFile(s.tty, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer tty.Close()
	fb, err := openKMS()
	if err != nil {
		if fb, err = openFramebuffer(fbPath); err != nil {
			return
		}
	}
	defer ioctl(tty, kdSetMode, kdText)
	defer fb.close()
	ioctl(tty, kdSetMode, kdGraphics)
	o := ownScreen()
	w, h := img.Rect.Dx(), img.Rect.Dy()
	src := make([]uint32, w*h)
	for i := range src {
		src[i] = binary.BigEndian.Uint32(img.Pix[i*4:]) >> 8
	}
	fb.clear()
	fb.fit(w, h, o).draw(fb, src, 0, 0, w, h, make([]uint32, max(fb.w, 1)), make([]byte, fb.w*4))
	fb.flush()
	for plugged := pluggedIn(); ctx.Err() == nil && s.want() && ownScreen() == o; pause(ctx, 100*time.Millisecond) {
		if time.Now().UnixMilli()%2000 < 100 && pluggedIn() != plugged {
			return // it is drawn again for the other monitor
		}
	}
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
