package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/label"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The server prints reports itself. CUPS's drivers and filters turn a PDF into
// what the printer understands, but its service does not run: the list of
// documents that wait is ours, so that it outlives a restart, and so that a USB
// printer that is shared too takes turns with everybody else, see printers.go.

// ReportPrinter is a printer that this server prints on. It is saved.
type ReportPrinter struct {
	ID    string        `json:"id"`
	Name  string        `json:"name"`
	USB   *proto.USBRef `json:"usb,omitempty"` // on the server or on a client, or
	Via   string        `json:"via,omitempty"` // in the network: PrintIPP or PrintRaw
	Host  string        `json:"host,omitempty"`
	Port  int           `json:"port,omitempty"`
	Model string        `json:"model,omitempty"` // CUPS's name of the driver. Empty: the printer needs none
	Paper string        `json:"paper"`
}

const (
	PrintIPP = "ipp" // without a driver
	PrintRaw = "raw"
)

// PaperRules say what is printed without being asked for.
type PaperRules struct {
	Printer string    `json:"printer"` // ID
	Events  []string  `json:"events"`  // of alertKinds
	Summary *When     `json:"summary,omitempty"`
	Next    time.Time `json:"next,omitzero"` // the next summary
}

// PaperJob is a document on its way to a printer.
type PaperJob struct {
	ID      string    `json:"id"`
	Printer string    `json:"printer"`
	Title   string    `json:"title"`
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	State   string    `json:"state"` // of the Job constants
	Error   string    `json:"error,omitempty"`
	Ended   time.Time `json:"ended,omitzero"`
	Events  bool      `json:"events,omitempty"` // takes more events while it waits

	Doc   *Document `json:"doc,omitempty"` // gone once it is printed
	After time.Time `json:"after,omitzero"`
	Tries int       `json:"tries,omitempty"` // that broke off on the way

	Labels []label.Label `json:"labels,omitempty"` // instead of Doc, for the label printer
}

const (
	maxPaperWaiting = 50
	keepPaperJobs   = 30
	maxPaperEvents  = 200
	eventsTogether  = 2 * time.Minute // events that come so soon after each other share a page
	paperRetry      = 30 * time.Second
	paperTries      = 3
	paperConvert    = 5 * time.Minute
)

type paperManager struct {
	mu   sync.Mutex
	jobs []*PaperJob // oldest first
	stop map[string]context.CancelFunc
	kick chan struct{}

	modelMu sync.Mutex
	models  []PrinterModel

	// Tests have their own.
	convert func(ctx context.Context, p *ReportPrinter, d *Document, dir string) (string, error)
	send    func(ctx context.Context, p *ReportPrinter, file, title string) error
	ready   func(p *ReportPrinter) error
}

var (
	reportPrinterRE = regexp.MustCompile(`^q[0-9a-f]{8}$`)
	modelRE         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:/_.,+() -]{0,250}\.ppd(\.gz)?$`)
	papers          = []string{"Letter", "A4", "Legal"}
	errNoPaper      = errors.New("that printer is not set up any more")
)

func (s *State) reportPrinter(id string) *ReportPrinter {
	for _, p := range s.ReportPrinters {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (s *State) checkReportPrinters() error {
	ids := map[string]bool{}
	for _, p := range s.ReportPrinters {
		if p == nil || ids[p.ID] || !reportPrinterRE.MatchString(p.ID) || p.validate() != nil {
			return errors.New("its list of printers for reports is damaged")
		}
		ids[p.ID] = true
	}
	return nil
}

func (p *ReportPrinter) validate() error {
	p.Name = strings.Join(strings.Fields(p.Name), " ")
	if p.Name == "" || len(p.Name) > 60 || unsafeText.MatchString(p.Name) {
		return errors.New("give the printer a name of up to 60 letters, digits and spaces")
	}
	if !slices.Contains(papers, p.Paper) {
		return errors.New("choose the paper size")
	}
	if p.Model != "" && (!modelRE.MatchString(p.Model) || strings.Contains(p.Model, "..")) {
		return errors.New("choose the model of the printer from the list")
	}
	if p.USB != nil {
		if p.Via, p.Host, p.Port = "", "", 0; p.Model == "" {
			return errors.New("choose the model of the printer from the list")
		}
		return checkUSBRef(p.USB)
	}
	p.Host = strings.TrimSpace(p.Host)
	if a, err := netip.ParseAddr(p.Host); !hostRE.MatchString(p.Host) && (err != nil || !a.Is4()) {
		return errors.New("enter the printer's name or IPv4 address")
	}
	switch p.Via {
	case PrintIPP:
		p.Model, p.Port = "", cmp.Or(p.Port, 631)
	case PrintRaw:
		if p.Port = cmp.Or(p.Port, 9100); p.Model == "" {
			return errors.New("choose the model of the printer from the list")
		}
	default:
		return errors.New("choose how the printer is connected")
	}
	if p.Port < 1 || p.Port > 65535 {
		return errors.New("the port must be between 1 and 65535")
	}
	return nil
}

func (p *ReportPrinter) address() string { return net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) }
func (p *ReportPrinter) uri() string     { return "ipp://" + p.address() + "/ipp/print" }

// ---- the documents that wait ----

func (s *Server) initPaper() {
	m := &s.paper
	m.stop, m.kick = map[string]context.CancelFunc{}, make(chan struct{}, 1)
	m.convert, m.send, m.ready = s.convertPaper, s.sendPaper, s.paperReady
	b, err := os.ReadFile(s.paperFile())
	if err != nil {
		return
	}
	if err := json.Unmarshal(b, &m.jobs); err != nil {
		log.Print("the list of documents to print is damaged: ", err)
		m.jobs = nil
	}
	m.jobs = slices.DeleteFunc(m.jobs, func(j *PaperJob) bool { return j == nil })
	for _, j := range m.jobs {
		if j.State == proto.JobRunning {
			j.State, j.Ended, j.Error = proto.JobFailed, time.Now(), "the server restarted while this was printing"
		}
	}
}

func (s *Server) paperFile() string { return filepath.Join(s.cfg.DataDir, "paper.json") }

// savePaper needs the lock.
func (s *Server) savePaper() {
	m := &s.paper
	for old := len(m.jobs) - keepPaperJobs; old > 0; old-- {
		i := slices.IndexFunc(m.jobs, func(j *PaperJob) bool { return j.State != proto.JobWaiting && j.State != proto.JobRunning })
		if i < 0 {
			break
		}
		m.jobs = slices.Delete(m.jobs, i, i+1)
	}
	b, err := json.Marshal(m.jobs)
	if err == nil {
		err = writeAtomic(s.paperFile(), b, 0o600)
	}
	if err != nil {
		log.Print("save the documents to print: ", err)
	}
}

func (m *paperManager) wake() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// printDoc puts a document on the list of a printer.
func (s *Server) printDoc(ctx context.Context, printer string, d *Document) (string, error) {
	p := s.store.Get().reportPrinter(printer)
	if p == nil {
		return "", errNoPaper
	}
	title := d.Title
	if d.About != "" {
		title += ", " + d.About
	}
	j := &PaperJob{ID: "p" + randomHex(6), Printer: p.ID, Title: title, By: originOf(ctx).user, At: time.Now(), State: proto.JobWaiting, Doc: d}
	return j.ID, s.addPaper(j)
}

func (s *Server) addPaper(j *PaperJob) error {
	m := &s.paper
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, x := range m.jobs {
		if x.Printer == j.Printer && x.State == proto.JobWaiting {
			n++
		}
	}
	if n >= maxPaperWaiting {
		return errors.New("too many documents wait for this printer already. Turn it on, or delete some of them")
	}
	m.jobs = append(m.jobs, j)
	s.savePaper()
	m.wake()
	return nil
}

// printEvent prints a problem that is mailed too, if that kind is wanted on paper.
// While the page waits, more events are added to it.
func (s *Server) printEvent(kind, subject, text string) {
	st := s.store.Get()
	if st.Paper == nil || !slices.Contains(st.Paper.Events, kind) || st.reportPrinter(st.Paper.Printer) == nil {
		return
	}
	now := time.Now()
	sec := DocSection{Title: now.In(st.zone()).Format("2006-01-02 15:04") + "  " + subject, Text: trace.Mask(text, nil)}
	m := &s.paper
	m.mu.Lock()
	for _, j := range m.jobs {
		if j.Events && j.State == proto.JobWaiting && j.Printer == st.Paper.Printer && j.Doc != nil {
			if len(j.Doc.Sections) < maxPaperEvents {
				j.Doc.Sections = append(j.Doc.Sections, sec)
				s.savePaper()
			}
			m.mu.Unlock()
			return
		}
	}
	m.mu.Unlock()
	err := s.addPaper(&PaperJob{ID: "p" + randomHex(6), Printer: st.Paper.Printer, Title: "Events", By: userSystem, At: now, State: proto.JobWaiting, Events: true, After: now.Add(eventsTogether),
		Doc: &Document{Title: "Events", At: now, Sections: []DocSection{sec}}})
	if err != nil {
		s.events.add(s.ctx, 0, "Print the event "+subject, err)
	}
}

func (s *Server) runPaper(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.paper.kick:
		}
		s.summaryDue(time.Now())
		s.startPaper(ctx, time.Now())
	}
}

// summaryDue prints the regular summary.
func (s *Server) summaryDue(now time.Time) {
	st := s.store.Get()
	r := st.Paper
	if r == nil || r.Summary == nil || now.Before(r.Next) {
		return
	}
	first := r.Next.IsZero()
	s.store.Update(func(st *State) error {
		if st.Paper != nil && st.Paper.Summary != nil {
			x := *st.Paper
			x.Next = x.Summary.next(now, st.zone())
			st.Paper = &x
		}
		return nil
	})
	if first {
		return
	}
	d, err := s.report(ReportSummary, 0)
	if err == nil {
		_, err = s.printDoc(s.ctx, r.Printer, d)
	}
	if err != nil {
		s.events.add(s.ctx, 0, "Print the summary", err)
	}
}

// startPaper begins the next document of every printer that is free.
func (s *Server) startPaper(ctx context.Context, now time.Time) {
	m := &s.paper
	m.mu.Lock()
	defer m.mu.Unlock()
	busy := map[string]bool{}
	for _, j := range m.jobs {
		if j.State == proto.JobRunning {
			busy[j.Printer] = true
		}
	}
	for _, j := range m.jobs {
		if j.State != proto.JobWaiting || busy[j.Printer] || now.Before(j.After) {
			continue
		}
		busy[j.Printer] = true
		if j.Printer == labelPrinter {
			if s.labelDevice() == nil {
				j.Error, j.After = errNoLabelPrinter.Error(), now.Add(labelRetry)
				continue
			}
			j.State = proto.JobRunning
			jctx, cancel := context.WithCancel(ctx)
			m.stop[j.ID] = cancel
			go s.doLabels(jctx, cancel, *j)
			continue
		}
		p := s.store.Get().reportPrinter(j.Printer)
		if p == nil {
			j.State, j.Ended, j.Error = proto.JobFailed, now, errNoPaper.Error()
			s.savePaper()
			continue
		}
		if err := m.ready(p); err != nil {
			j.Error, j.After = err.Error(), now.Add(paperRetry) // not worth a write to the save area
			continue
		}
		j.State, j.Error = proto.JobRunning, ""
		jctx, cancel := context.WithCancel(ctx)
		m.stop[j.ID] = cancel
		go s.doPaper(jctx, cancel, p, j.ID, j.Title, j.By, j.Doc)
	}
}

func (s *Server) doPaper(ctx context.Context, cancel context.CancelFunc, p *ReportPrinter, id, title, user string, d *Document) {
	defer cancel()
	tctx, t := s.events.begin(by(ctx, user), 0, "Print "+title+" on "+p.Name)
	sent := false
	err := func() error {
		if d == nil {
			return errors.New("the document is gone")
		}
		dir, err := os.MkdirTemp("", "orch-paper-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		cctx, stop := context.WithTimeout(tctx, paperConvert)
		defer stop()
		file, err := s.paper.convert(cctx, p, d, dir)
		if err != nil {
			return err
		}
		sent = true
		return s.paper.send(tctx, p, file, title)
	}()
	canceled := ctx.Err() != nil && s.ctx.Err() == nil
	if canceled {
		err = errors.New("canceled")
	}
	t.end(err)
	s.endPaper(id, func(j *PaperJob) {
		j.Error = errText(err)
		switch {
		case err == nil:
			j.State, j.Ended, j.Doc = proto.JobPassed, time.Now(), nil
		case canceled:
			j.State, j.Ended, j.Error = proto.JobCanceled, time.Now(), ""
		case sent && j.Tries+1 < paperTries:
			j.Tries++
			j.State, j.After = proto.JobWaiting, time.Now().Add(paperRetry)
		default:
			j.State, j.Ended = proto.JobFailed, time.Now()
		}
	})
}

// endPaper notes how a try to print ended.
func (s *Server) endPaper(id string, f func(*PaperJob)) {
	m := &s.paper
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.stop, id)
	for _, j := range m.jobs {
		if j.ID == id {
			f(j)
		}
	}
	s.savePaper()
	m.wake()
}

// ---- from a document to the printer ----

// paperReady looks whether the printer can be reached at all.
func (s *Server) paperReady(p *ReportPrinter) error {
	if p.USB == nil {
		c, err := net.DialTimeout("tcp", p.address(), 2*time.Second)
		if err != nil {
			return errors.New("the printer does not answer. It may be turned off")
		}
		c.Close()
		return nil
	}
	l, _, err := s.usbDevices(s.store.Get(), p.USB.From)
	if err == nil {
		_, err = p.USB.Find(l)
	}
	if err != nil {
		return fmt.Errorf("the printer can't be reached: %w", err)
	}
	return nil
}

// makePDF lets the browser of the server's own screen print into a file.
func (s *Server) makePDF(ctx context.Context, d *Document, paper, dir string) (string, error) {
	page, err := d.html(s.store.Get(), paper)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "page.html"), page, 0o644); err != nil {
		return "", err
	}
	out := filepath.Join(dir, "page.pdf")
	_, err = s.runPaperUser(ctx, dir, alone, "chromium", "--headless", "--disable-gpu", "--no-pdf-header-footer", "--disable-extensions", "--disable-background-networking",
		"--disable-component-update", "--no-first-run", "--user-data-dir="+filepath.Join(dir, "browser"), "--print-to-pdf="+out, "file://"+filepath.Join(dir, "page.html"))
	if fi, e := os.Stat(out); e != nil || fi.Size() == 0 {
		return "", fmt.Errorf("the PDF could not be made: %w", cmp.Or(err, e, errors.New("it is empty")))
	}
	return out, nil
}

const paperUser = "orchgui" // made by the image build

// alone starts the browser without a network, as its page has nothing to load,
// and without the policies for the browser on this server's own screen, which
// forbid it to print and to open files.
var alone = []string{"unshare", "--mount", "--net", "sh", "-c", `mount -t tmpfs tmpfs /etc/chromium/policies && exec "$@"`, "sh"}

// asPaperUser runs a program on files in dir without the rights of root.
func (s *Server) asPaperUser(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return s.runPaperUser(ctx, dir, nil, args...)
}

func (s *Server) runPaperUser(ctx context.Context, dir string, in []string, args ...string) ([]byte, error) {
	if err := exec.Command("chown", "-R", paperUser+":", dir).Run(); err != nil {
		return nil, err
	}
	// runuser sets HOME to that of the user, which does not exist.
	args = slices.Concat(in, []string{"runuser", "-u", paperUser, "--", "env", "HOME=" + dir}, args)
	cmd := trace.Command(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "TMPDIR=" + dir, "LANG=C.UTF-8"}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		if l := strings.Split(strings.TrimSpace(errOut.String()), "\n"); l[len(l)-1] != "" {
			err = fmt.Errorf("%w: %s", err, clip(l[len(l)-1], 300))
		}
	}
	return out, err
}

// convertPaper turns a document into what the printer understands.
func (s *Server) convertPaper(ctx context.Context, p *ReportPrinter, d *Document, dir string) (string, error) {
	pdf, err := s.makePDF(trace.Step(ctx, "Making the PDF"), d, p.Paper, dir)
	if err != nil {
		return "", err
	}
	ctx = trace.Step(ctx, "Preparing it for the printer")
	from := []string{"/usr/lib/cups/daemon/cups-driverd", "cat", p.Model}
	if p.Model == "" { // the printer itself tells what it can
		from = []string{"/usr/lib/cups/driver/driverless", "cat", "driverless:" + p.uri()}
	}
	ppd, err := s.asPaperUser(ctx, dir, from...)
	if err == nil {
		i := bytes.Index(ppd, []byte("*PPD-Adobe"))
		if i < 0 {
			err = errors.New("there is no driver for it")
		} else {
			err = os.WriteFile(filepath.Join(dir, "printer.ppd"), ppd[i:], 0o644)
		}
	}
	if err != nil {
		if p.Model == "" {
			return "", errors.New("this printer does not print without a driver. Change it under Settings, Printer, and choose its model")
		}
		return "", fmt.Errorf("the driver could not be loaded: %w", err)
	}
	out := filepath.Join(dir, "out.prn")
	_, err = s.asPaperUser(ctx, dir, "sh", "-c", `exec cupsfilter -p "$1" -m printer/orch -e -o media="$2" "$3" > "$4"`, "sh", filepath.Join(dir, "printer.ppd"), p.Paper, pdf, out)
	if fi, e := os.Stat(out); err != nil || e != nil || fi.Size() == 0 {
		return "", fmt.Errorf("the driver could not prepare the page: %w", cmp.Or(err, e, errors.New("it made nothing")))
	}
	return out, nil
}

func (s *Server) sendPaper(ctx context.Context, p *ReportPrinter, file, title string) error {
	ctx = trace.Step(ctx, "Sending it to the printer")
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	if p.Via == PrintIPP {
		return sendIPP(ctx, p, f, title)
	}
	run := trace.Begin(ctx, "send the page to "+p.Name)
	if p.USB != nil {
		err = s.sendUSB(ctx, p, f)
	} else {
		err = sendRaw(ctx, p.address(), f)
	}
	run.End(err)
	return err
}

// sharedTurn is where to wait for a printer that everybody can use. It is own
// for one that isn't shared.
func (s *Server) sharedTurn(ref proto.USBRef, own chan struct{}) chan struct{} {
	for _, x := range s.store.Get().Printers {
		if x.Device.Same(ref) {
			s.printers.mu.Lock()
			if y := s.printers.m[x.ID]; y != nil {
				own = y.turn
			}
			s.printers.mu.Unlock()
		}
	}
	return own
}

func sendRaw(ctx context.Context, addr string, f io.Reader) error {
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return errors.New("the printer does not answer")
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	if _, err := io.Copy(c, f); err != nil { // waits while the printer has no paper
		return errors.New("the connection to the printer was lost")
	}
	c.(*net.TCPConn).CloseWrite()
	c.SetReadDeadline(time.Now().Add(time.Minute))
	io.Copy(io.Discard, c) // until the printer has taken everything
	return nil
}

// sendUSB waits for the turn of the printer, and then does what it does for the
// computers of others.
func (s *Server) sendUSB(ctx context.Context, p *ReportPrinter, f io.Reader) error {
	port := &printerPort{id: p.ID, turn: s.sharedTurn(*p.USB, make(chan struct{}, 1)), last: &printJob{}}
	select {
	case port.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-port.turn }()
	mine, theirs := net.Pipe()
	defer mine.Close()
	defer context.AfterFunc(ctx, func() { mine.Close() })()
	go io.Copy(io.Discard, mine)
	go func() {
		io.Copy(mine, f)
		mine.Close()
	}()
	first := make([]byte, 32<<10)
	n, err := theirs.Read(first)
	if n == 0 {
		return cmp.Or(err, errors.New("there is nothing to print"))
	}
	return s.printJob(port, theirs, first[:n])
}

// sendIPP uses CUPS's own program, which also waits until the page is out.
func sendIPP(ctx context.Context, p *ReportPrinter, f *os.File, title string) error {
	head := make([]byte, 8)
	n, _ := f.ReadAt(head, 0)
	cmd := trace.Command(ctx, "/usr/lib/cups/backend/ipp", "1", "orchestration", title, "1", "media="+p.Paper, f.Name())
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "DEVICE_URI=" + p.uri(), "FINAL_CONTENT_TYPE=" + printFormat(head[:n]), "CONTENT_TYPE=application/pdf", "LANG=C.UTF-8", "PRINTER=orch"}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	why := "the printer refused the page"
	for l := range strings.Lines(string(out)) {
		if t, ok := strings.CutPrefix(strings.TrimSpace(l), "ERROR: "); ok {
			why = "the printer refused the page: " + t
		}
	}
	return errors.New(why)
}

// printFormat tells by its beginning what the driver has made.
func printFormat(b []byte) string {
	for start, kind := range map[string]string{"%PDF": "application/pdf", "RaS2": "image/pwg-raster", "UNIRAST": "image/urf", "%!": "application/postscript", "\xff\xd8": "image/jpeg"} {
		if bytes.HasPrefix(b, []byte(start)) {
			return kind
		}
	}
	return "application/octet-stream"
}

// ---- models ----

type PrinterModel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	device string // what such a printer says about itself
}

// printerModels lists the drivers. It takes a moment the first time.
func (s *Server) printerModels(ctx context.Context) ([]PrinterModel, error) {
	m := &s.paper
	m.modelMu.Lock()
	defer m.modelMu.Unlock()
	if m.models != nil {
		return m.models, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	b, err := exec.CommandContext(ctx, "/usr/lib/cups/daemon/cups-driverd", "list", "1", "0", "").Output()
	if err != nil {
		return nil, errors.New("the list of printer models can't be read")
	}
	m.models = parseModels(b)
	return m.models, nil
}

// parseModels reads an answer in IPP's format.
func parseModels(b []byte) []PrinterModel {
	out := []PrinterModel{}
	i := bytes.Index(b, []byte("\n\n"))
	if i < 0 || len(b) < i+2+8 {
		return out
	}
	b = b[i+2+8:]
	var cur PrinterModel
	add := func() {
		if cur.ID != "" && modelRE.MatchString(cur.ID) {
			out = append(out, cur)
		}
		cur = PrinterModel{}
	}
	name := ""
	field := func() (string, bool) {
		if len(b) < 2 || len(b) < 2+int(binary.BigEndian.Uint16(b)) {
			return "", false
		}
		n := int(binary.BigEndian.Uint16(b))
		v := string(b[2 : 2+n])
		b = b[2+n:]
		return v, true
	}
	for len(b) > 0 {
		tag := b[0]
		b = b[1:]
		if tag < 0x10 { // another driver begins, or the end
			if add(); tag == 3 {
				break
			}
			continue
		}
		n, ok := field()
		v, ok2 := field()
		if !ok || !ok2 {
			break
		}
		if n != "" {
			name = n
		}
		switch name {
		case "ppd-name":
			cur.ID = v
		case "ppd-make-and-model":
			cur.Name = v
		case "ppd-device-id":
			cur.device = v
		}
	}
	add()
	slices.SortStableFunc(out, func(a, b PrinterModel) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out
}

var (
	wordRE     = regexp.MustCompile(`[a-z]*\d[a-z0-9]*|[a-z]+`)
	plainWords = []string{"professional", "pro", "series", "printer", "recommended", "foomatic", "driver", "hewlett", "packard", "usb", "inc", "ltd", "corp"}
)

func modelWords(s string) []string {
	return slices.DeleteFunc(wordRE.FindAllString(strings.ToLower(s), -1), func(w string) bool { return slices.Contains(plainWords, w) })
}

// suggestModels finds the drivers that fit the name of a USB device, the best
// first. The number of the model has to be the same.
func suggestModels(l []PrinterModel, device string) []PrinterModel {
	want := modelWords(device)
	number := func(w string) bool { return strings.ContainsAny(w, "0123456789") && len(w) > 2 }
	if !slices.ContainsFunc(want, number) {
		return []PrinterModel{}
	}
	type hit struct {
		m     PrinterModel
		score int
	}
	var hits []hit
	for _, m := range l {
		name, _, _ := strings.Cut(m.Name, " Foomatic/")
		have, score, ok := modelWords(name+" "+m.device), 0, true
		for _, w := range want {
			if slices.Contains(have, w) {
				score += 10
			} else if number(w) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		for _, w := range modelWords(name) { // another model of the same family
			if !slices.Contains(want, w) {
				score--
			}
		}
		if strings.Contains(m.Name, "(recommended)") {
			score += 2
		}
		if strings.Contains(m.Name, "plugin") { // needs a part that only the maker may hand out
			score -= 8
		}
		hits = append(hits, hit{m, score})
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return b.score - a.score })
	out := []PrinterModel{}
	for _, h := range hits[:min(len(hits), 8)] {
		out = append(out, h.m)
	}
	return out
}

// ---- web interface ----

type paperView struct {
	Printers []reportPrinterView `json:"printers"`
	Rules    *PaperRules         `json:"rules"`
	Jobs     []PaperJob          `json:"jobs"` // newest first, without what is in them
}

type reportPrinterView struct {
	*ReportPrinter
	On      string `json:"on"`
	Problem string `json:"problem,omitempty"`
}

func (s *Server) paperView(st *State) paperView {
	v := paperView{Printers: []reportPrinterView{}, Rules: st.Paper, Jobs: []PaperJob{}}
	if v.Rules == nil {
		v.Rules = &PaperRules{Events: []string{}}
	}
	for _, p := range st.ReportPrinters {
		x := reportPrinterView{ReportPrinter: p, On: p.Host}
		if p.USB != nil { // a printer in the network is asked only when there is something to print
			x.On, x.Problem = st.machineName(p.USB.From), errText(s.paperReady(p))
		}
		v.Printers = append(v.Printers, x)
	}
	s.paper.mu.Lock()
	defer s.paper.mu.Unlock()
	for _, j := range slices.Backward(s.paper.jobs) {
		x := *j
		x.Doc, x.Labels = nil, nil
		v.Jobs = append(v.Jobs, x)
	}
	return v
}

func (s *Server) paperRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		var p ReportPrinter
		if !readJSON(w, r, &p) {
			return
		}
		p.ID = r.PathValue("id")
		isNew := p.ID == ""
		if isNew {
			p.ID = "q" + randomHex(4)
		}
		if err := p.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if !s.save(w, func(st *State) error {
			for _, x := range st.ReportPrinters {
				if x.ID == p.ID {
					continue
				}
				if strings.EqualFold(x.Name, p.Name) {
					return errors.New("another printer already has that name")
				}
				if x.USB != nil && p.USB != nil && x.USB.Same(*p.USB) {
					return fmt.Errorf("this printer is already set up as %s", x.Name)
				}
			}
			if isNew {
				if len(st.ReportPrinters) >= 20 {
					return errors.New("no more than 20 printers can be set up")
				}
				st.ReportPrinters = append(st.ReportPrinters, &p)
				if st.Paper == nil || st.reportPrinter(st.Paper.Printer) == nil { // the first one is the one for everything
					x := PaperRules{Events: []string{}}
					if st.Paper != nil {
						x = *st.Paper
					}
					x.Printer = p.ID
					st.Paper = &x
				}
				return nil
			}
			i := slices.IndexFunc(st.ReportPrinters, func(x *ReportPrinter) bool { return x.ID == p.ID })
			if i < 0 {
				return errNoPaper
			}
			st.ReportPrinters[i] = &p
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Printer "+p.Name+" for reports saved", nil)
		s.paper.wake()
		writeJSON(w, map[string]string{"id": p.ID})
	}
	mux.HandleFunc("POST /api/report-printers", put)
	mux.HandleFunc("PUT /api/report-printers/{id}", put)
	mux.HandleFunc("DELETE /api/report-printers/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		if !s.save(w, func(st *State) error {
			p := st.reportPrinter(id)
			if p == nil {
				return errNoPaper
			}
			name = p.Name
			st.ReportPrinters = slices.DeleteFunc(st.ReportPrinters, func(x *ReportPrinter) bool { return x.ID == id })
			if st.Paper != nil && st.Paper.Printer == id {
				x := *st.Paper
				if x.Printer = ""; len(st.ReportPrinters) > 0 {
					x.Printer = st.ReportPrinters[0].ID
				}
				st.Paper = &x
			}
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Printer "+name+" for reports removed", nil)
		s.paper.wake()
		writeJSON(w, ok)
	})
	mux.HandleFunc("GET /api/printer-models", func(w http.ResponseWriter, r *http.Request) {
		l, err := s.printerModels(r.Context())
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		out := map[string]any{"suggested": suggestModels(l, r.URL.Query().Get("device"))}
		if r.URL.Query().Get("all") != "" {
			out["all"] = l
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /api/report-printers/{id}/test", func(w http.ResponseWriter, r *http.Request) {
		p := s.store.Get().reportPrinter(r.PathValue("id"))
		if p == nil {
			httpError(w, http.StatusNotFound, errNoPaper)
			return
		}
		s.answerPrint(w, r, p.ID, testPage(p))
	})
	mux.HandleFunc("PUT /api/paper-rules", func(w http.ResponseWriter, r *http.Request) {
		var in PaperRules
		if !readJSON(w, r, &in) {
			return
		}
		in.Next = time.Time{}
		in.Events = slices.DeleteFunc(append([]string{}, in.Events...), func(k string) bool { return !slices.Contains(alertKinds, k) })
		if in.Summary != nil {
			if err := in.Summary.validate(); err != nil {
				httpError(w, http.StatusBadRequest, err)
				return
			}
		}
		if s.save(w, func(st *State) error {
			if st.reportPrinter(in.Printer) == nil {
				return errors.New("set up a printer first")
			}
			if in.Summary != nil {
				in.Next = in.Summary.next(time.Now(), st.zone())
			}
			st.Paper = &in
			return nil
		}) {
			s.events.add(r.Context(), 0, "What is printed automatically saved", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/paper-jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		m := &s.paper
		m.mu.Lock()
		defer m.mu.Unlock()
		i := slices.IndexFunc(m.jobs, func(j *PaperJob) bool { return j.ID == r.PathValue("id") })
		if i < 0 {
			httpError(w, http.StatusNotFound, errors.New("that document is not in the list any more"))
			return
		}
		if stop := m.stop[m.jobs[i].ID]; stop != nil {
			stop()
		} else {
			m.jobs = slices.Delete(m.jobs, i, i+1)
			s.savePaper()
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/paper-jobs/{id}/again", func(w http.ResponseWriter, r *http.Request) {
		m := &s.paper
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, j := range m.jobs {
			if j.ID == r.PathValue("id") && (j.Doc != nil || j.Labels != nil) && m.stop[j.ID] == nil {
				j.State, j.Error, j.After, j.Ended, j.Tries = proto.JobWaiting, "", time.Time{}, time.Time{}, 0
				s.savePaper()
				m.wake()
				writeJSON(w, ok)
				return
			}
		}
		httpError(w, http.StatusNotFound, errors.New("that document is not in the list any more"))
	})
	read := func(w http.ResponseWriter, kind string, client int) *Document {
		d, err := s.report(kind, client)
		if err != nil {
			httpError(w, http.StatusConflict, err)
		}
		return d
	}
	mux.HandleFunc("POST /api/reports/{kind}/print", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Client  int    `json:"client"`
			Printer string `json:"printer"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if d := read(w, r.PathValue("kind"), in.Client); d != nil {
			s.answerPrint(w, r, in.Printer, d)
		}
	})
	mux.HandleFunc("GET /api/reports/{kind}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutPrefix(r.PathValue("kind"), incidentPrefix); ok && s.auth.account(r).ReadOnly {
			if x, err := s.incidents.get(id); err == nil && x.Names {
				httpError(w, http.StatusForbidden, errors.New("this report has the names of people, so only administrators can open it"))
				return
			}
		}
		client, _ := strconv.Atoi(r.URL.Query().Get("client"))
		d := read(w, r.PathValue("kind"), client)
		if d == nil {
			return
		}
		b, err := s.reportPDF(r.Context(), d)
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="`+d.fileName(s.store.Get())+`"`)
		w.Write(b)
	})
}

// reportPDF is a report as a file, on the paper of the printer for reports.
func (s *Server) reportPDF(ctx context.Context, d *Document) ([]byte, error) {
	st, paper := s.store.Get(), papers[0]
	if st.Paper != nil {
		if p := st.reportPrinter(st.Paper.Printer); p != nil {
			paper = p.Paper
		}
	}
	dir, err := os.MkdirTemp("", "orch-paper-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, paperConvert)
	defer cancel()
	f, err := s.makePDF(ctx, d, paper, dir)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(f)
}

func (s *Server) answerPrint(w http.ResponseWriter, r *http.Request, printer string, d *Document) {
	id, err := s.printDoc(r.Context(), printer, d)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]string{"id": id})
}

func testPage(p *ReportPrinter) *Document {
	driver := cmp.Or(p.Model, "none, the printer needs no driver")
	return &Document{Title: "Test page", About: p.Name, At: time.Now(), Sections: []DocSection{
		{Text: "If you can read this, the printer works."},
		{Facts: [][2]string{{"Printer", p.Name}, {"Paper", p.Paper}, {"Driver", driver}}},
		{Title: "Letters", Text: "ABCDEFGHIJKLMNOPQRSTUVWXYZ abcdefghijklmnopqrstuvwxyz 0123456789\nÄÖÜ äöü ß é è ñ ç € £ § @ # % & ( ) [ ] { } < >"},
		{Title: "Lines", Head: []string{"Left", "Middle", "Right"}, Rows: [][]string{{"The lines go", "from edge to edge", "without gaps"}, {"1", "2", "3"}, {"4", "5", "6"}}},
	}}
}
