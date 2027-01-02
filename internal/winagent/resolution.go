package winagent

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Windows in one of our VMs should have the size of the client's monitor.

// resolutionArg starts the copy that changes the size, see startCopy.
const resolutionArg = "resolution"

// followScreen sets the desktop to the size of the VM's monitor. It does that
// once for each new size, so that a size that somebody picks later stays.
//
// Windows remembers the old one otherwise. With Fast Startup it even goes on to
// draw rows of the old length after a start, and the picture is scrambled. So
// that is turned off.
func (a *Agent) followScreen(ctx context.Context, size string) {
	if err := a.m.noFastStartup(); err != nil {
		log.Print("turning off Fast Startup: ", err)
	}
	file := filepath.Join(a.dir, "screen-size")
	if b, _ := os.ReadFile(file); strings.TrimSpace(string(b)) == size {
		return
	}
	for last := ""; ctx.Err() == nil; {
		err := a.m.resolution(ctx, size)
		if err == nil {
			log.Printf("the desktop follows the VM's monitor, %s", size)
			if err := os.WriteFile(file, []byte(size), 0o600); err != nil {
				log.Print(err)
			}
			return
		}
		if last != err.Error() {
			last = err.Error()
			log.Printf("size of the desktop: %v. Trying again", err) // such as while nobody is signed in
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

type mode struct{ w, h int }

func parseMode(s string) (mode, error) {
	var m mode
	if n, _ := fmt.Sscanf(s, "%dx%d", &m.w, &m.h); n != 2 || m.w < 640 || m.h < 480 {
		return m, fmt.Errorf("%q is no size of a screen", s)
	}
	return m, nil
}

// nearest picks the mode of this size, or else the largest that fits into it.
func nearest(l []mode, want mode) (mode, bool) {
	var best mode
	for _, m := range l {
		if m == want {
			return m, true
		}
		if m.w <= want.w && m.h <= want.h && m.w*m.h > best.w*best.h {
			best = m
		}
	}
	return best, best.w > 0
}
