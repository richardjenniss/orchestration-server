package agent

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// USB drives of other machines that this Linux uses itself. From here on they are
// drives like its own: VMs, jobs, shares and, on the server, storages can have them.

var borrowedDrives = &driveLinks{m: map[string]driveLink{}}

type driveLinks struct {
	mu sync.Mutex
	m  map[string]driveLink // by the position here, such as 5-1
}

type driveLink struct {
	link string
	conn net.Conn
}

// port returns the position of the borrowed drive that a path in /sys belongs to, or nothing.
func (l *driveLinks) port(sys string) string {
	p, err := filepath.EvalSymlinks(sys)
	if err != nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range strings.Split(p, "/") {
		if _, ok := l.m[x]; ok {
			return x
		}
	}
	return ""
}

func (l *driveLinks) closeAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range l.m {
		x.conn.Close()
	}
}

// look has the hardware of this machine read again.
func (a *Agent) look() {
	select {
	case a.rescan <- struct{}{}:
	default:
	}
}

// borrowDrive connects a drive of another machine. t carries its data and is
// closed when the connection ends, and then the channel is closed.
func (a *Agent) borrowDrive(link string, info proto.USBInfo, t net.Conn) (<-chan struct{}, error) {
	c, num, err := borrowUSB(info)
	if err != nil {
		t.Close()
		return nil, err
	}
	piped, ended := make(chan struct{}), make(chan struct{})
	go func() {
		proto.Pipe(c, t)
		close(piped)
	}()
	pos, err := waitBorrowed(num)
	if err != nil {
		c.Close()
		return nil, err
	}
	l := borrowedDrives
	l.mu.Lock()
	l.m[pos] = driveLink{link, c}
	l.mu.Unlock()
	a.look() // udev may have told about it already
	go func() {
		<-piped
		l.mu.Lock()
		if l.m[pos].link == link {
			delete(l.m, pos)
		}
		l.mu.Unlock()
		a.look()
		close(ended)
	}()
	return ended, nil
}

// BorrowDrive is the same for the server.
func (l *Local) BorrowDrive(link string, info proto.USBInfo, t net.Conn) (<-chan struct{}, error) {
	return l.a.borrowDrive(link, info, t)
}

// borrowedIdle refuses while something on this machine uses a borrowed drive.
func (a *Agent) borrowedIdle(ctx context.Context, link string) error {
	pos := ""
	borrowedDrives.mu.Lock()
	for p, x := range borrowedDrives.m {
		if x.link == link {
			pos = p
		}
	}
	borrowedDrives.mu.Unlock()
	if pos == "" {
		return nil
	}
	taken := a.takenDrives()
	l, _ := filepath.Glob(usbDir(pos) + "/*/host*/target*/*/block/*")
	for _, b := range l {
		name := filepath.Base(b)
		if slices.ContainsFunc(taken, func(d string) bool {
			p, err := filepath.EvalSymlinks(d)
			return err == nil && strings.HasPrefix(filepath.Base(p), name)
		}) {
			return errors.New("a VM, a share or a running job uses this drive. End that first")
		}
		if checkFree(ctx, "/dev/"+name) != nil {
			return errors.New("this drive is in use, for example as a storage. End that first")
		}
	}
	return freeBlocks(ctx, usbDir(pos))
}
