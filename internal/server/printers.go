package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A shared printer is a USB printer on any machine that runs our Linux. Everybody
// on the client network reaches it at this server's address, each printer at a
// port of its own, in the way that network printers call raw or JetDirect: what
// arrives goes to the printer as it is. So the address stays the same when the
// printer moves to another client, and clients need no open port.

// Printer is saved.
type Printer struct {
	ID     string       `json:"id"`
	Name   string       `json:"name"`
	TCP    int          `json:"tcp"`
	Device proto.USBRef `json:"device"`
}

const (
	firstPrinterPort = 9100
	lastPrinterPort  = 9199
	maxWaitingPrints = 50
	printIdle        = 5 * time.Minute  // a computer that sends nothing for so long is gone
	printerPatience  = 20 * time.Second // how long a job waits for a printer that is not there
)

var (
	printerIDRE  = regexp.MustCompile(`^r[0-9a-f]{8}$`)
	errNoPrinter = errors.New("that printer is not shared any more")
)

func (s *State) printer(id string) *Printer {
	for _, p := range s.Printers {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (s *State) checkPrinters() error {
	ids, ports := map[string]bool{}, map[int]bool{}
	for _, p := range s.Printers {
		if p == nil || !printerIDRE.MatchString(p.ID) || ids[p.ID] || ports[p.TCP] || p.TCP < firstPrinterPort || p.TCP > lastPrinterPort || checkUSBRef(&p.Device) != nil {
			return errors.New("its list of printers is damaged")
		}
		ids[p.ID], ports[p.TCP] = true, true
	}
	return nil
}

// printerAt is the shared printer in a USB port, or nil.
func (s *Server) printerAt(st *State, at usbPort) *Printer {
	for _, p := range st.Printers {
		if p.Device.From != at.From {
			continue
		}
		if l, _, err := s.usbDevices(st, at.From); err == nil {
			if d, err := p.Device.Find(l); err == nil && d.ID == at.Port {
				return p
			}
		}
	}
	return nil
}

// printJob is the running or the last job of a printer. Nothing of it is saved.
type printJob struct {
	From    string    `json:"from"` // address of the computer
	Started time.Time `json:"started"`
	Bytes   int64     `json:"bytes"`
	State   string    `json:"state"`
	Error   string    `json:"error,omitempty"`
}

const (
	printRunning = "running"
	printWaiting = "waiting" // the printer takes nothing, such as without paper
	printDone    = "done"
	printFailed  = "failed"
)

type printerPort struct {
	id, addr string
	ln       net.Listener
	err      string
	turn     chan struct{} // one job at a time

	mu      sync.Mutex
	last    *printJob
	waiting int
}

type printerManager struct {
	mu sync.Mutex
	m  map[string]*printerPort
}

func (p *printerPort) update(f func(*printJob)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last != nil {
		f(p.last)
	}
}

// syncPrinters opens a port for each shared printer and closes the others. It
// tries again when the address is not there yet.
func (s *Server) syncPrinters() {
	st := s.store.Get()
	host := st.Settings.IP()
	if s.cfg.Dev {
		host = "127.0.0.1"
	}
	s.printers.mu.Lock()
	defer s.printers.mu.Unlock()
	for id, p := range s.printers.m {
		x := st.printer(id)
		if x != nil && p.addr == net.JoinHostPort(host, fmt.Sprint(x.TCP)) && p.ln != nil {
			continue
		}
		if p.ln != nil {
			p.ln.Close()
			p.ln = nil
		}
		if x == nil {
			delete(s.printers.m, id)
		}
	}
	for _, x := range st.Printers {
		p := s.printers.m[x.ID]
		if p == nil {
			p = &printerPort{id: x.ID, turn: make(chan struct{}, 1)}
			s.printers.m[x.ID] = p
		}
		if p.ln != nil {
			continue
		}
		p.addr = net.JoinHostPort(host, fmt.Sprint(x.TCP))
		ln, err := net.Listen("tcp4", p.addr)
		if p.err = errText(err); err != nil {
			continue
		}
		p.ln = ln
		go s.acceptPrints(p, ln)
	}
}

func (s *Server) acceptPrints(p *printerPort, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) && s.ctx.Err() == nil {
				time.Sleep(time.Second)
				continue
			}
			return
		}
		p.mu.Lock()
		full := p.waiting >= maxWaitingPrints
		if !full {
			p.waiting++
		}
		p.mu.Unlock()
		if full {
			c.Close()
			continue
		}
		go func() {
			defer c.Close()
			s.servePrint(p, c)
			p.mu.Lock()
			p.waiting--
			p.mu.Unlock()
		}()
	}
}

// servePrint sends what a computer prints to the printer.
func (s *Server) servePrint(p *printerPort, c net.Conn) {
	// Some programs only look whether somebody answers. The printer stays free
	// for others until there is something to print.
	first := make([]byte, 32<<10)
	c.SetReadDeadline(time.Now().Add(printIdle))
	n, err := c.Read(first)
	if n == 0 || err != nil && !errors.Is(err, io.EOF) {
		return
	}
	select {
	case p.turn <- struct{}{}:
	case <-s.ctx.Done():
		return
	}
	defer func() { <-p.turn }()
	from, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	p.mu.Lock()
	p.last = &printJob{From: from, Started: time.Now(), State: printRunning}
	p.mu.Unlock()
	err = s.printJob(p, c, first[:n])
	p.update(func(j *printJob) {
		if j.State, j.Error = printDone, errText(err); err != nil {
			j.State = printFailed
		}
	})
	if err != nil {
		name := p.id
		if x := s.store.Get().printer(p.id); x != nil {
			name = x.Name
		}
		s.events.add(s.ctx, 0, "Print on "+name+" from "+from, err)
	}
}

func (s *Server) printJob(p *printerPort, c net.Conn, first []byte) error {
	var pr net.Conn
	var a *agentConn
	var err error
	for end := time.Now().Add(printerPatience); ; time.Sleep(2 * time.Second) {
		if pr, a, err = s.openPrinter(p.id); err == nil {
			break
		}
		if time.Now().After(end) || s.ctx.Err() != nil {
			return err
		}
	}
	defer pr.Close()
	stop := context.AfterFunc(s.ctx, func() { pr.Close() })
	defer stop()
	ended := make(chan struct{})
	defer close(ended)
	go func() { // a client that crashed doesn't close the connection
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for a != nil {
			select {
			case <-ended:
				return
			case <-t.C:
				if a.gone() {
					pr.Close()
					return
				}
			}
		}
	}()

	result := make(chan error, 1)
	fail := func(err error) { result <- err; c.Close() } // so that the computer prints it again
	go func() {                                          // what comes back from the printer
		for {
			kind, b, err := proto.ReadFrame(pr)
			switch {
			case err != nil:
				fail(errors.New("the connection to the printer was lost"))
			case kind == proto.FrameEnd && len(b) > 0:
				fail(errors.New(string(b)))
			case kind == proto.FrameEnd:
				result <- nil
			case kind == proto.FrameWait:
				p.update(func(j *printJob) { j.State = printWaiting })
				continue
			case kind == proto.FrameData:
				c.SetWriteDeadline(time.Now().Add(10 * time.Second))
				c.Write(b) // a computer that doesn't listen misses nothing it asked for
				continue
			default:
				continue
			}
			return
		}
	}()
	b := first
	buf := make([]byte, 32<<10)
	for {
		if err := proto.WriteFrame(pr, proto.FrameData, b); err != nil {
			break
		}
		p.update(func(j *printJob) { j.Bytes += int64(len(b)); j.State = printRunning })
		c.SetReadDeadline(time.Now().Add(printIdle))
		n, err := c.Read(buf)
		if b = buf[:n]; n == 0 && err != nil {
			break
		}
	}
	proto.WriteFrame(pr, proto.FrameEnd, nil)
	return <-result
}

// openPrinter connects to the printer, wherever it is plugged in. The client
// is nil when that is this server.
func (s *Server) openPrinter(id string) (net.Conn, *agentConn, error) {
	st := s.store.Get()
	var ref *proto.USBRef
	if p := st.printer(id); p != nil {
		ref = &p.Device
	} else if q := st.reportPrinter(id); q != nil && q.USB != nil {
		ref = q.USB
	} else {
		return nil, nil, errNoPrinter
	}
	l, a, err := s.usbDevices(st, ref.From)
	if err != nil {
		return nil, nil, err
	}
	d, err := ref.Find(l)
	if err != nil {
		return nil, nil, fmt.Errorf("the printer can't be reached: %w", err)
	}
	if a == nil {
		c, err := agent.OpenPrinter(d.ID, d.Kind)
		return c, nil, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	c, _, err := s.openTunnel(ctx, a, proto.CmdPrint, func(t string) any {
		return proto.USBPrint{Tunnel: t, Port: d.ID, Kind: d.Kind}
	})
	return c, a, err
}

// ---- web interface ----

type printerView struct {
	*Printer
	Address string    `json:"address"`
	On      string    `json:"on"`                // the machine that it is plugged into
	Problem string    `json:"problem,omitempty"` // why nothing can be printed now
	Waiting int       `json:"waiting"`           // computers that are connected
	Last    *printJob `json:"last"`
}

func (s *Server) printerViews(st *State) []printerView {
	out := []printerView{}
	for _, p := range st.Printers {
		v := printerView{Printer: p, Address: st.Settings.IP(), On: st.machineName(p.Device.From)}
		l, _, err := s.usbDevices(st, p.Device.From)
		if err == nil {
			_, err = p.Device.Find(l)
		}
		v.Problem = errText(err)
		s.printers.mu.Lock()
		if x := s.printers.m[p.ID]; x != nil {
			if x.err != "" {
				v.Problem = "the server can't open the port for it: " + x.err
			}
			x.mu.Lock()
			v.Waiting = x.waiting
			if x.last != nil {
				j := *x.last
				v.Last = &j
			}
			x.mu.Unlock()
		}
		s.printers.mu.Unlock()
		out = append(out, v)
	}
	return out
}

func (s *State) putPrinter(p *Printer) error {
	p.Name = strings.Join(strings.Fields(p.Name), " ")
	if p.Name == "" || len(p.Name) > 60 || unsafeText.MatchString(p.Name) {
		return errors.New("give the printer a name of up to 60 letters, digits and spaces")
	}
	if err := checkUSBRef(&p.Device); err != nil {
		return err
	}
	used := map[int]bool{}
	for _, x := range s.Printers {
		if x.ID == p.ID {
			continue
		}
		if strings.EqualFold(x.Name, p.Name) {
			return errors.New("another printer already has that name")
		}
		if x.Device.Same(p.Device) {
			return fmt.Errorf("this printer is already shared as %s", x.Name)
		}
		used[x.TCP] = true
	}
	if old := s.printer(p.ID); old != nil {
		p.TCP = old.TCP // the computers that print have it in their settings
		*old = *p
		return nil
	}
	for p.TCP = firstPrinterPort; used[p.TCP]; p.TCP++ {
	}
	if p.TCP > lastPrinterPort {
		return errors.New("too many printers are shared")
	}
	s.Printers = append(s.Printers, p)
	return nil
}

func (s *Server) printerRoutes(mux *http.ServeMux) {
	put := func(w http.ResponseWriter, r *http.Request) {
		var p Printer
		if !readJSON(w, r, &p) {
			return
		}
		p.ID = r.PathValue("id")
		isNew := p.ID == ""
		if isNew {
			p.ID = "r" + randomHex(4)
		}
		if s.save(w, func(st *State) error {
			old := st.printer(p.ID)
			if !isNew && old == nil {
				return errNoPrinter
			}
			if isNew || !old.Device.Same(p.Device) {
				l, _, err := s.usbDevices(st, p.Device.From)
				if err != nil {
					return err
				}
				d, err := p.Device.Find(l)
				if err != nil {
					return fmt.Errorf("this printer can't be shared: %w", err)
				}
				if !strings.Contains(d.Class, "Printer") {
					return errors.New("this device is not a printer")
				}
				if err := s.usbTaken(st, usbPort{p.Device.From, d.ID}); err != nil {
					return err
				}
			}
			return st.putPrinter(&p)
		}) {
			what := " shared"
			if !isNew {
				what = " changed"
			}
			s.events.add(r.Context(), 0, "Printer "+p.Name+what, nil)
			writeJSON(w, map[string]string{"id": p.ID})
		}
	}
	mux.HandleFunc("POST /api/printers", put)
	mux.HandleFunc("PUT /api/printers/{id}", put)
	mux.HandleFunc("DELETE /api/printers/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		if s.save(w, func(st *State) error {
			p := st.printer(id)
			if p == nil {
				return errNoPrinter
			}
			name = p.Name
			st.Printers = slices.DeleteFunc(st.Printers, func(x *Printer) bool { return x.ID == id })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Printer "+name+" is not shared any more", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}
