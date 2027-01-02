package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var errUnplugged = errors.New("the printer was unplugged or turned off")

// printerNode is the kernel's device for the printer in a USB port.
func printerNode(port, kind string) (string, error) {
	dir := usbDir(port)
	if !usbIDRE.MatchString(port) || readFile(dir+"/idVendor")+":"+readFile(dir+"/idProduct") != kind {
		return "", errUnplugged
	}
	l, _ := filepath.Glob(dir + "/" + port + ":*/usbmisc/lp*")
	if len(l) == 0 {
		return "", errors.New("Linux does not see a printer in this device")
	}
	return "/dev/usb/" + filepath.Base(l[0]), nil
}

// OpenPrinter starts Print for a printer of this machine.
func OpenPrinter(port, kind string) (net.Conn, error) {
	fd, err := openPrinter(port, kind)
	if err != nil {
		return nil, err
	}
	a, b := net.Pipe()
	go printTo(fd, b)
	return a, nil
}

func (a *Agent) print(ctx context.Context, in *proto.USBPrint) error {
	fd, err := openPrinter(in.Port, in.Kind)
	if err != nil {
		return err
	}
	t, err := a.tunnel(in.Tunnel)
	if err != nil {
		unix.Close(fd)
		return err
	}
	a.lent.prints.Store(t, true)
	go func() {
		printTo(fd, t)
		a.lent.prints.Delete(t)
	}()
	return nil
}

func openPrinter(port, kind string) (int, error) {
	node, err := printerNode(port, kind)
	if err != nil {
		return 0, err
	}
	fd, err := unix.Open(node, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.EBUSY) {
		return 0, errors.New("the printer is busy")
	}
	if err != nil {
		return 0, fmt.Errorf("the printer can't be opened: %w", err)
	}
	return fd, nil
}

// printTo writes the frames from c to the printer and sends back what it
// answers. At the end it waits until the printer has taken everything.
func printTo(fd int, c net.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	answers := make(chan struct{})
	go func() {
		defer close(answers)
		readPrinter(ctx, fd, c)
	}()
	err := writePrinter(fd, c)
	cancel()
	<-answers
	unix.Close(fd)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	sendFrame(c, proto.FrameEnd, []byte(msg))
	c.Close()
}

func sendFrame(c net.Conn, kind byte, b []byte) error {
	c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return proto.WriteFrame(c, kind, b)
}

func writePrinter(fd int, c net.Conn) error {
	// ready waits until the printer took what it got so far. While that lasts, the
	// server hears about it, which also shows whether the connection still works.
	ready := func() error {
		for i := 1; ; i++ {
			p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			if _, err := unix.Poll(p, 1000); err != nil && !errors.Is(err, unix.EINTR) {
				return err
			}
			if p[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				return errUnplugged
			}
			if p[0].Revents&unix.POLLOUT != 0 {
				return nil
			}
			if i%5 == 0 {
				if err := sendFrame(c, proto.FrameWait, nil); err != nil {
					return err
				}
			}
		}
	}
	for {
		kind, b, err := proto.ReadFrame(c)
		if err != nil {
			return errors.New("the connection to the server was lost")
		}
		if kind == proto.FrameEnd {
			return ready()
		}
		for len(b) > 0 {
			if err := ready(); err != nil {
				return err
			}
			n, err := unix.Write(fd, b)
			switch {
			case err == nil:
				b = b[n:]
			case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
			case errors.Is(err, unix.ENODEV):
				return errUnplugged
			default:
				return fmt.Errorf("the printer refused the data: %w", err)
			}
		}
	}
}

func readPrinter(ctx context.Context, fd int, c net.Conn) {
	b := make([]byte, 8192)
	for ctx.Err() == nil {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		unix.Poll(p, 200)
		if p[0].Revents&(unix.POLLHUP|unix.POLLNVAL) != 0 {
			return
		}
		if p[0].Revents&unix.POLLIN == 0 {
			continue
		}
		n, err := unix.Read(fd, b)
		if err != nil && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return // many printers can't answer
		}
		if n <= 0 { // some say again and again that they have nothing
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if sendFrame(c, proto.FrameData, b[:n]) != nil {
			return
		}
	}
}
