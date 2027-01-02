package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/label"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Asset labels show a QR code with the address of the asset in GLPI, followed by
// its name. They come out of a Brother label printer that is plugged into this
// server. It needs no setup: the first one that is found is used. The labels
// wait in the same list as the documents of the other printers, see paper.go.

// LabelSettings are saved.
type LabelSettings struct {
	Tape int  `json:"tape"` // mm, 0: the printer says it
	Auto bool `json:"auto"` // tick the label by itself for what is new in GLPI
}

const (
	labelPrinter = "labels" // the printer of these jobs
	maxLabels    = 100      // at once
	labelTime    = time.Minute
)

type labelState struct {
	turn chan struct{} // one connection at a time

	mu   sync.Mutex
	tape int // that was in the printer last

	open func() (net.Conn, error) // tests have their own
}

func (s *State) labels() LabelSettings {
	if s.Labels == nil {
		return LabelSettings{}
	}
	return *s.Labels
}

// labelDevice finds the label printer, or nil.
func (s *Server) labelDevice() *proto.Device {
	l, _, err := s.usbDevices(s.store.Get(), 0)
	if err != nil {
		return nil
	}
	for i := range l {
		if l[i].Bus == "usb" && label.Models[l[i].Kind] != "" {
			return &l[i]
		}
	}
	return nil
}

var errNoLabelPrinter = errors.New("no label printer is plugged into this server, or it is turned off")

func (s *Server) openLabelPrinter() (net.Conn, error) {
	d := s.labelDevice()
	if d == nil {
		return nil, errNoLabelPrinter
	}
	return agent.OpenPrinter(d.ID, d.Kind)
}

// withLabelPrinter runs f while the printer is ours alone.
func (s *Server) withLabelPrinter(ctx context.Context, f func(*label.Printer) error) error {
	turn := s.labelling.turn
	if d := s.labelDevice(); d != nil { // it can be shared with everybody, too
		turn = s.sharedTurn(proto.USBRef{Kind: d.Kind, Serial: d.Serial, Port: d.ID}, turn)
	}
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return errors.New("the label printer is busy")
	}
	defer func() { <-turn }()
	c, err := s.labelling.open()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	in, ended := make(chan []byte, 16), make(chan string, 1)
	go func() {
		defer close(in)
		for {
			kind, b, err := proto.ReadFrame(c)
			if err != nil || kind == proto.FrameEnd {
				ended <- string(b)
				return
			}
			if kind == proto.FrameData {
				select {
				case in <- b:
				default: // nobody listens any more
				}
			}
		}
	}()
	err = f(&label.Printer{Patience: labelTime, In: in, Send: func(b []byte) error {
		for len(b) > 0 {
			n := min(len(b), 16<<10)
			if err := proto.WriteFrame(c, proto.FrameData, b[:n]); err != nil {
				return errors.New("the connection to the label printer was lost")
			}
			b = b[n:]
		}
		return nil
	}})
	// The printer has to take everything before the connection ends.
	why := ""
	c.SetWriteDeadline(time.Now().Add(labelTime))
	if proto.WriteFrame(c, proto.FrameEnd, nil) == nil {
		select {
		case why = <-ended:
		case <-time.After(labelTime):
			why = "the label printer does not take the data"
		}
	}
	c.Close()
	if why == "" {
		select {
		case why = <-ended:
		default:
		}
	}
	if why != "" && (err == nil || ctx.Err() == nil) {
		return errors.New(why)
	}
	return err
}

// askTape looks which tape is in the printer, and whether it can print.
func (s *Server) askTape(ctx context.Context, p *label.Printer) (int, error) {
	set := s.store.Get().labels()
	x, err := p.Ask(ctx)
	if err != nil {
		return 0, err
	}
	if x == nil {
		if set.Tape == 0 {
			return 0, errors.New("the label printer doesn't say which tape is in it. Choose the width of the tape under Settings, Printer")
		}
		return set.Tape, nil
	}
	if err := x.Problem(); err != nil {
		return 0, err
	}
	s.labelling.mu.Lock()
	s.labelling.tape = x.Width
	s.labelling.mu.Unlock()
	return x.Width, nil
}

// likelyTape is the width for a preview.
func (s *Server) likelyTape() int {
	s.labelling.mu.Lock()
	defer s.labelling.mu.Unlock()
	for _, n := range []int{s.labelling.tape, s.store.Get().labels().Tape} {
		if n != 0 {
			return n
		}
	}
	return slices.Max(label.Widths)
}

// printLabels prints the labels of a job. begin is called when the printer is
// ready. Without that, nothing came out and the job can wait.
func (s *Server) printLabels(ctx context.Context, l []label.Label, begin func() context.Context) error {
	return s.withLabelPrinter(ctx, func(p *label.Printer) error {
		tape, err := s.askTape(ctx, p)
		if err != nil {
			return err
		}
		var pics []*image.Gray
		for _, x := range l {
			img, err := label.Draw(x, tape)
			if err != nil {
				return err // another tape may do
			}
			pics = append(pics, img)
		}
		ctx := trace.Step(begin(), fmt.Sprintf("Printing on a tape of %d mm", tape))
		run := trace.Begin(ctx, fmt.Sprintf("send %s to the label printer", countOf(len(l), "label")))
		n, err := p.Print(ctx, pics, tape)
		run.End(err)
		if err != nil && n > 0 {
			err = fmt.Errorf("only %d of %d labels came out: %w", n, len(l), err)
		}
		return err
	})
}

func countOf(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// addLabels puts labels on the list.
func (s *Server) addLabels(user string, l []label.Label) (string, error) {
	title := "Label for " + l[0].Name
	if len(l) > 1 {
		title = fmt.Sprintf("%d labels: %s", len(l), l[0].Name)
		if slices.ContainsFunc(l, func(x label.Label) bool { return x != l[0] }) {
			title += " and others"
		}
	}
	j := &PaperJob{ID: "p" + randomHex(6), Printer: labelPrinter, Title: clip(title, 200), By: user, At: time.Now(), State: proto.JobWaiting, Labels: l}
	return j.ID, s.addPaper(j)
}

// doLabels is doPaper for labels. A label is never printed twice by itself.
func (s *Server) doLabels(ctx context.Context, cancel context.CancelFunc, j PaperJob) {
	defer cancel()
	var t *work
	err := s.printLabels(ctx, j.Labels, func() context.Context {
		tctx, x := s.events.begin(by(ctx, j.By), 0, "Print "+lowerTitle(j.Title))
		t = x
		return tctx
	})
	canceled := ctx.Err() != nil && s.ctx.Err() == nil
	if canceled {
		err = errors.New("canceled")
	}
	if t != nil {
		t.end(err)
	}
	s.endPaper(j.ID, func(x *PaperJob) {
		if x.Error = errText(err); err != nil && !canceled && t == nil {
			x.State, x.After = proto.JobWaiting, time.Now().Add(labelRetry)
			return
		}
		switch {
		case err == nil:
			x.State, x.Ended, x.Labels = proto.JobPassed, time.Now(), nil
		case canceled:
			x.State, x.Ended, x.Error = proto.JobCanceled, time.Now(), ""
		default:
			x.State, x.Ended = proto.JobFailed, time.Now()
		}
	})
}

const labelRetry = 10 * time.Second // somebody stands at the printer with the tape

func lowerTitle(s string) string { return strings.ToLower(s[:1]) + s[1:] }

// ---- the address on the label ----

var pathRE = regexp.MustCompile(`^[A-Za-z0-9/._~-]*$`)

// nameURL checks an address that people open. It needs a name, because an IP
// address on a label is wrong as soon as GLPI moves.
func nameURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || !pathRE.MatchString(u.Path) || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(s) > 200 {
		return nil, errors.New("the address with GLPI's name is not valid. It looks like https://glpi.example.com")
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil || !hostRE.MatchString(u.Hostname()) {
		return nil, errors.New("enter GLPI's name there, not its IP address. It looks like https://glpi.example.com")
	}
	for _, l := range strings.Split(strings.TrimSuffix(u.Hostname(), "."), ".") { // BIND refuses all of its settings for one bad name
		if l == "" || len(l) > 63 || strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") {
			return nil, errors.New("GLPI's name is not valid. It looks like glpi.example.com")
		}
	}
	return u, nil
}

// withoutPort takes the port out of an address. Labels never have one: a label
// stays on a machine for years, and GLPI may move to another server and port.
// The web server behind the name sends people on to the right port.
func withoutPort(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Port() == "" {
		return s
	}
	u.Host = u.Hostname()
	return u.String()
}

// labelBase is GLPI's address as labels have it.
func (s *State) labelBase() (string, error) {
	if s.GLPI == nil {
		return "", errNoGLPI
	}
	base := s.GLPI.Link
	if base == "" {
		base = s.GLPI.URL
	}
	if _, err := nameURL(base); err != nil {
		return "", errors.New("GLPI has no name yet. Enter its name under Server > GLPI, because labels hold that name")
	}
	return strings.TrimSuffix(withoutPort(base), "/"), nil
}

// lostPort returns the address on the labels if it doesn't lead to shown, the
// address of GLPI with its port. It is empty if that works or there is no port.
func (g *GLPISettings) lostPort(ctx context.Context, shown string) string {
	shown = strings.TrimSuffix(shown, "/")
	short := withoutPort(shown)
	if _, err := nameURL(shown); err != nil || short == shown {
		return ""
	}
	d := &net.Dialer{}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := d.DialContext(ctx, network, addr)
		var de *net.DNSError
		if a, ok := g.ip(); ok && g.LinkDNS && errors.As(err, &de) { // our DNS server gets the name only when this is saved
			_, port, _ := net.SplitHostPort(addr)
			return d.DialContext(ctx, network, net.JoinHostPort(a, port))
		}
		return c, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if samePage(ctx, dial, short, shown) {
		return ""
	}
	return short
}

// samePage says whether the page of an asset is the same one at both addresses,
// whatever GLPI answers to somebody who is not signed in.
func samePage(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), a, b string) bool {
	// Only the way matters here and nothing secret is sent, so any certificate will do.
	t := &http.Transport{DialContext: dial, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}
	c := &http.Client{Transport: t}
	end := func(base string) string {
		req, err := http.NewRequestWithContext(ctx, "GET", base+"/front/computer.form.php?id=1", nil)
		if err != nil {
			return ""
		}
		res, err := c.Do(req)
		if err != nil {
			return ""
		}
		res.Body.Close()
		return fmt.Sprint(res.StatusCode, " ", withoutPort(res.Request.URL.String()))
	}
	x := end(a)
	return x != "" && x == end(b)
}

// glpiRecord is the name that our DNS server answers for a GLPI that is not
// one of our services. zone is set when the name is outside of our own domain.
func (s *State) glpiRecord() (name, zone, address string) {
	g := s.GLPI
	if g == nil || !g.LinkDNS || g.Service != "" {
		return
	}
	u, err := nameURL(g.Link)
	a, ok := g.ip()
	if err != nil || !ok {
		return
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if n, ok := strings.CutSuffix(host, "."+s.Settings.Domain); ok {
		return n, "", a
	}
	if host == s.Settings.Domain || slices.ContainsFunc(s.Domains, func(d domainServer) bool { return d.Domain == host }) {
		return "", "", ""
	}
	return "", host, a
}

// ip is GLPI's IPv4 address, if that was entered.
func (g *GLPISettings) ip() (string, bool) {
	x := g.Address
	if !strings.Contains(x, "://") {
		x = "http://" + x
	}
	u, err := url.Parse(x)
	if err != nil {
		return "", false
	}
	a, err := netip.ParseAddr(u.Hostname())
	return a.String(), err == nil && a.Is4()
}

// checkName returns GLPI's name if nobody would find it, and the address that
// GLPI has in its own settings if that is another one than shown.
func (g *GLPISettings) checkName(ctx context.Context, shown, own string) (unknown, other string) {
	u, err := nameURL(shown)
	if err != nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := net.DefaultResolver.LookupHost(ctx, u.Hostname()); err != nil && !g.LinkDNS && g.Service == "" {
		unknown = u.Hostname()
	}
	if o, err := url.Parse(own); err == nil && own != "" {
		have, want := o.Scheme+"://"+o.Host+o.Path, strings.TrimSuffix(shown, "/")
		if !strings.EqualFold(have, want) && !strings.EqualFold(have, withoutPort(want)) {
			other = own
		}
	}
	return unknown, other
}

func (g *GLPISettings) checkLink() error {
	g.Link = strings.TrimSuffix(strings.TrimSpace(g.Link), "/")
	if g.Link == "" {
		g.LinkDNS = false
		return nil
	}
	if !strings.Contains(g.Link, "://") {
		g.Link = "https://" + g.Link
	}
	u, err := nameURL(g.Link)
	if err != nil {
		return err
	}
	if _, ok := g.ip(); g.LinkDNS && g.Service == "" && (!ok || !strings.Contains(u.Hostname(), ".")) {
		return errors.New("to add GLPI's name to the DNS server, enter GLPI's IP address as its address, and a full name such as glpi.example.com")
	}
	return nil
}

// ---- which assets ----

type labelItem struct {
	label.Label
	Client int    `json:"client"` // 0 with a device, and for this server
	Device string `json:"device,omitempty"`
	Image  string `json:"image,omitempty"`
	id     int    // in GLPI
	page   string // in GLPI, with its port
}

// findAssets looks the machines and devices up in GLPI.
func (s *Server) findAssets(ctx context.Context, clients []int, devices []string) (found, missing []labelItem, err error) {
	st := s.store.Get()
	found, missing = []labelItem{}, []labelItem{}
	err = s.withGLPI(ctx, func(c *glpi.Client) error {
		add := func(x labelItem, name string, m *glpi.Match, err error) error {
			if err != nil {
				return err
			}
			if m == nil {
				x.Name = name
				missing = append(missing, x)
				return nil
			}
			x.Name, x.URL, x.id, x.page = m.Name, withoutPort(m.URL), m.ID, m.URL
			if strings.TrimSpace(x.Name) == "" {
				x.Name = name
			}
			found = append(found, x)
			return nil
		}
		for _, id := range clients {
			var hw proto.Hardware
			name := "orchestration-server"
			if id == serverRecord {
				hw = agent.LocalHardware(ctx)
			} else {
				x := st.client(id)
				if x == nil {
					return errors.New("that client does not exist any more")
				}
				hw, name = x.hostHardware(), x.Name
			}
			m, err := c.FindComputer(ctx, &hw)
			if err := add(labelItem{Client: id}, name, m, err); err != nil {
				return err
			}
		}
		for _, id := range devices {
			d := st.netDevice(id)
			if d == nil {
				return errors.New("no such network device")
			}
			m, err := c.FindDevice(ctx, &netscan.Device{Name: d.Name, Serial: d.Serial})
			name := d.Name
			if name == "" {
				name = d.Address
			}
			if err := add(labelItem{Device: id}, name, m, err); err != nil {
				return err
			}
		}
		return nil
	})
	return found, missing, err
}

// labelAfter is called when something was sent to GLPI.
func (s *Server) labelAfter(user, name, link string, rep *glpi.Report) {
	_, err := s.store.Get().labelBase()
	if err == nil {
		_, err = s.addLabels(user, []label.Label{{Name: name, URL: withoutPort(link)}})
	}
	if err != nil {
		rep.Problems = append(rep.Problems, "the label was not printed: "+err.Error())
	}
}

// ---- web interface ----

type labelView struct {
	LabelSettings
	Printer string `json:"printer"`           // model, empty without one
	Last    int    `json:"last"`              // width of the tape that was in it last
	Problem string `json:"problem,omitempty"` // why there can be no labels at all
	Widths  []int  `json:"widths"`
	Base    string `json:"base"`
}

func (s *Server) labelView(st *State) labelView {
	v := labelView{LabelSettings: st.labels(), Widths: label.Widths}
	if d := s.labelDevice(); d != nil {
		v.Printer = label.Models[d.Kind]
	}
	s.labelling.mu.Lock()
	v.Last = s.labelling.tape
	s.labelling.mu.Unlock()
	base, err := st.labelBase()
	v.Base, v.Problem = base, errText(err)
	return v
}

func (s *Server) labelRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/label-settings", func(w http.ResponseWriter, r *http.Request) {
		var in LabelSettings
		if !readJSON(w, r, &in) {
			return
		}
		if in.Tape != 0 && label.CheckWidth(in.Tape) != nil {
			httpError(w, http.StatusBadRequest, errors.New("choose the width of the tape"))
			return
		}
		if s.save(w, func(st *State) error { st.Labels = &in; return nil }) {
			s.events.add(r.Context(), 0, "Settings for asset labels saved", nil)
			s.paper.wake()
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
	// The preview also asks the printer for its tape, so that it shows what will come out.
	mux.HandleFunc("POST /api/labels/preview", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Clients []int    `json:"clients"`
			Devices []string `json:"devices"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if n := len(in.Clients) + len(in.Devices); n == 0 || n > maxLabels {
			httpError(w, http.StatusBadRequest, fmt.Errorf("choose 1 to %d assets", maxLabels))
			return
		}
		if _, err := s.store.Get().labelBase(); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		found, missing, err := s.findAssets(ctx, in.Clients, in.Devices)
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		tape, problem := s.lookAtTape(ctx)
		for i := range found {
			if b, err := label.Preview(found[i].Label, tape); err != nil {
				problem = errText(err)
			} else {
				found[i].Image = "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
			}
		}
		out := map[string]any{"labels": found, "missing": missing, "tape": tape, "problem": problem}
		if g := s.store.Get().GLPI; g != nil && len(found) > 0 {
			shown := cmp.Or(g.Link, g.URL)
			out["shown"], out["lost"] = shown, g.lostPort(ctx, shown)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /api/labels/print", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Labels []label.Label `json:"labels"`
			Copies int           `json:"copies"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		base, err := s.store.Get().labelBase()
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		if in.Copies = max(in.Copies, 1); len(in.Labels) == 0 || in.Copies > maxLabels || len(in.Labels)*in.Copies > maxLabels {
			httpError(w, http.StatusBadRequest, fmt.Errorf("1 to %d labels can be printed at once", maxLabels))
			return
		}
		var l []label.Label
		for _, x := range in.Labels {
			if strings.TrimSpace(x.Name) == "" || len(x.Name) > 255 || len(x.URL) > 400 || !strings.HasPrefix(x.URL, base+"/front/") {
				httpError(w, http.StatusConflict, errors.New("the settings of GLPI changed meanwhile. Open the preview again"))
				return
			}
			for range in.Copies {
				l = append(l, x)
			}
		}
		s.answerLabels(w, r, l)
	})
	mux.HandleFunc("POST /api/labels/test", func(w http.ResponseWriter, r *http.Request) {
		st := s.store.Get()
		base, err := st.labelBase()
		if err != nil {
			base = "https://" + st.Settings.IP() // a phone can at least show it
		}
		s.answerLabels(w, r, []label.Label{{Name: "Test label", URL: base + "/"}})
	})
}

func (s *Server) answerLabels(w http.ResponseWriter, r *http.Request, l []label.Label) {
	id, err := s.addLabels(originOf(r.Context()).user, l)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]string{"id": id})
}

// lookAtTape asks the printer, but doesn't wait for one that is busy.
func (s *Server) lookAtTape(ctx context.Context) (int, string) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tape := 0
	err := s.withLabelPrinter(ctx, func(p *label.Printer) (err error) {
		tape, err = s.askTape(ctx, p)
		return err
	})
	if tape == 0 {
		if tape = s.likelyTape(); label.CheckWidth(tape) != nil {
			tape = slices.Max(label.Widths)
		}
	}
	return tape, errText(err)
}
