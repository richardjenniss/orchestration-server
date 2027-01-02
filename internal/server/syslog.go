package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/switches"
)

// The syslog server, an rsyslog in a container. It keeps the logs of switches, routers
// and all other services, and hands those of the devices to the agent of Wazuh, see
// data/syslog-setup.sh. Services send theirs with data/syslog-client.sh.

const (
	syslogPort = "514"
	syslogTLS  = "6514"
	syslogRELP = "2514" // for our own containers, which wait until each message is confirmed
)

type syslogService struct {
	Days int `json:"days"` // that messages are kept
	GB   int `json:"gb"`   // and how much room they get
	// Nets may send. Empty: the client network and the other networks of this server.
	Nets []string `json:"nets"`
	// Silent is after how many hours without a message a device counts as silent. 0: never.
	Silent int `json:"silent"`
	// Devices are those that somebody gave a name or excepted from Silent, by address.
	Devices map[string]logDevice `json:"devices,omitempty"`
	// Routers are the switch logins of routers that were told to send here.
	Routers []string `json:"routers,omitempty"`
}

type logDevice struct {
	Name  string `json:"name,omitempty"`
	Quiet bool   `json:"quiet,omitempty"` // may be silent
}

func (l *syslogService) check(disk int) error {
	switch {
	case l == nil:
		return errors.New("the settings of the syslog server are missing")
	case l.Days < 1 || l.Days > 3650:
		return errors.New("messages can be kept from 1 to 3650 days")
	case l.GB < 1 || l.GB > disk-10:
		return fmt.Errorf("with a disk of %d GB, the messages can take from 1 to %d GB", disk, max(1, disk-10))
	case l.Silent < 0 || l.Silent > 24*90:
		return errors.New("a device can count as silent after 1 to 2160 hours, or never with 0")
	case len(l.Nets) > 50 || len(l.Devices) > 5000:
		return errors.New("the list of networks or devices is too long")
	}
	for i, n := range l.Nets {
		n = strings.TrimSpace(n)
		if !strings.Contains(n, "/") {
			n += "/32"
		}
		p, err := netip.ParsePrefix(n)
		if err != nil || !p.Addr().Is4() {
			return fmt.Errorf("%q is not a network such as 10.80.0.0/24, or an address", l.Nets[i])
		}
		l.Nets[i] = p.Masked().String()
	}
	slices.Sort(l.Nets)
	l.Nets = slices.Compact(l.Nets)
	for a, d := range l.Devices {
		if ip, err := netip.ParseAddr(a); err != nil || ip.String() != a || len(d.Name) > 60 || strings.ContainsFunc(d.Name, unicode.IsControl) {
			return errors.New("a device of the syslog server has a name or an address that is not valid")
		}
	}
	return nil
}

// with are new settings. What belongs to devices stays.
func (l *syslogService) with(in *syslogService) *syslogService {
	x := *l
	x.Days, x.GB, x.Silent, x.Nets = in.Days, in.GB, in.Silent, slices.Clone(in.Nets)
	return &x
}

func (s *State) syslog() *Service { return s.ready(svcSyslog) }

// logNets are the networks that may send to the syslog server.
func (s *State) logNets(l *syslogService) []string {
	if len(l.Nets) > 0 {
		return l.Nets
	}
	var out []string
	if p, err := netip.ParsePrefix(s.Settings.Address); err == nil {
		out = append(out, p.Masked().String())
	}
	for _, n := range s.Settings.Subnets {
		out = append(out, n.Network)
	}
	return out
}

// openPorts are those that the firewall of a service opens, besides SSH. A port can have
// the networks behind it that may use it.
func (s *State) openPorts(v *Service) string {
	if v.Kind != svcSyslog || v.Syslog == nil {
		return v.ports()
	}
	nets := strings.Join(s.logNets(v.Syslog), ",")
	out := syslogPort + "@" + nets + " udp/" + syslogPort + "@" + nets + " " + syslogTLS + "@" + nets
	var own []string
	for _, x := range s.Services {
		if x.ID != v.ID {
			own = append(own, x.Address)
		}
	}
	if len(own) > 0 {
		out += " " + syslogRELP + "@" + strings.Join(own, ",")
	}
	return out
}

// logNames are the names of all machines that this server knows, by address.
func (s *State) logNames(l *syslogService) map[string]string {
	out := map[string]string{}
	add := func(a, name string) {
		if ip, err := netip.ParseAddr(a); err == nil && name != "" && out[ip.String()] == "" {
			out[ip.String()] = name
		}
	}
	for a, d := range l.Devices {
		add(a, d.Name)
	}
	for _, v := range s.Services {
		add(v.Address, v.Host)
	}
	for _, c := range s.Clients {
		add(c.LastIP, c.Name)
	}
	for _, d := range s.mapDevices() {
		add(d.Address, d.Name)
	}
	add(s.Settings.Router, "router")
	add(s.Settings.IP(), "server")
	return out
}

// plainName is a name as a part of a line in a log.
func plainName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, name)
	return name[:min(len(name), 60)]
}

func (s *State) syslogSetup(v *Service) svc.Vars {
	var names strings.Builder
	l := s.logNames(v.Syslog)
	for _, a := range slices.Sorted(maps.Keys(l)) {
		fmt.Fprintf(&names, "%s %s\n", a, plainName(l[a]))
	}
	out := svc.Vars{"DAYS": strconv.Itoa(v.Syslog.Days), "GB": strconv.Itoa(v.Syslog.GB), "NAMES": names.String(), "SELF": v.Address, "WAZUH": "0", "LOCAL": ""}
	if w := s.wazuh(); w != nil {
		// Services with the agent report to Wazuh by themselves. Its own log would come
		// back to it again and again.
		local := []string{"127.0.0.1", w.Address}
		for _, x := range s.Services {
			if x.ID != w.ID && x.ID != v.ID && w.Wazuh.Services && !x.kind().Closed {
				local = append(local, x.Address)
			}
		}
		out["WAZUH"], out["LOCAL"] = "1", strings.Join(local, " ")
	}
	return out
}

// Logs that programs write into files by themselves, as a name and a pattern.
const apacheLogs = "apache /var/log/apache2/*.log"

var logFiles = map[string]string{
	svcGLPI:    apacheLogs + "\nglpi /var/log/glpi/*.log",
	svcWiki:    apacheLogs,
	svcFlow:    apacheLogs,
	svcNodeRED: apacheLogs,
	svcHome:    apacheLogs,
	svcZabbix:  apacheLogs + "\nzabbix /var/log/zabbix/*.log",
	svcMQTT:    "mosquitto /var/log/mosquitto/mosquitto.log",
}

// logClient is for syslog-client.sh, which connects a service with the syslog server. It
// is the same for every kind, so a new one only needs a line in logFiles, if at all.
func (s *State) logClient(v *Service) svc.Vars {
	l := s.syslog()
	if l == nil || v.Kind == svcSyslog {
		return nil
	}
	return svc.Vars{"SERVER": l.Address, "FILES": logFiles[v.Kind]}
}

// ---- who sends ----

// logWatch remembers what the syslog server said last about its devices.
type logWatch struct {
	mu      sync.Mutex
	at      time.Time
	asking  bool
	devices map[string]logSeen
}

type logSeen struct {
	Bytes int64
	At    time.Time
}

// watchLogs asks the syslog server who sent something, and tells when a device stopped.
func (s *Server) watchLogs(st *State, now time.Time) {
	v := st.syslog()
	x := &s.logs
	if v == nil {
		x.mu.Lock()
		x.devices, x.at = nil, time.Time{}
		x.mu.Unlock()
		s.endSilence(st, nil)
		return
	}
	x.mu.Lock()
	wait := x.asking || now.Sub(x.at) < time.Minute
	if !wait {
		x.asking, x.at = true, now
	}
	x.mu.Unlock()
	if wait {
		return
	}
	go func() {
		defer func() { x.mu.Lock(); x.asking = false; x.mu.Unlock() }()
		if !s.svc.running(v.ID) || s.svc.working(v.ID) != nil {
			return
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
		defer cancel()
		l, err := s.logDevices(ctx, v)
		if err != nil {
			return
		}
		x.mu.Lock()
		x.devices = l
		x.mu.Unlock()
		s.lookForSilence(s.store.Get(), time.Now())
	}()
}

func (s *Server) logDevices(ctx context.Context, v *Service) (map[string]logSeen, error) {
	h, err := s.svc.containers()
	if err != nil {
		return nil, err
	}
	out := map[string]logSeen{}
	err = h.Script(ctx, v.ID, svc.Script(nil, "syslog-devices"), func(l string) {
		f := strings.Fields(l)
		if len(f) != 4 || f[0] != "DEV" {
			return
		}
		n, err1 := strconv.ParseInt(f[2], 10, 64)
		at, err2 := strconv.ParseInt(f[3], 10, 64)
		if _, err := netip.ParseAddr(f[1]); err == nil && err1 == nil && err2 == nil {
			out[f[1]] = logSeen{n, time.Unix(at, 0)}
		}
	})
	return out, err
}

// lookForSilence raises an alert for each device that sent something before, and now
// doesn't any more. Services that are turned off may be silent.
func (s *Server) lookForSilence(st *State, now time.Time) {
	v := st.syslog()
	if v == nil {
		return
	}
	s.logs.mu.Lock()
	l := s.logs.devices
	s.logs.mu.Unlock()
	names, silent := st.logNames(v.Syslog), map[string]bool{}
	for a, d := range l {
		if s.logSilent(st, v, a, d, now) {
			silent[a] = true
			name := cmp.Or(names[a], a)
			if name != a {
				name += " (" + a + ")"
			}
			s.alert(AlertLogs, a, 0, name+" sends no log messages any more", fmt.Sprintf("The last message came at %s. Check whether the device is on, and whether it still has %s as its syslog server.\n\nWhen it may be silent, say so on the page of %s, under Devices.", d.At.In(st.zone()).Format("2006-01-02 15:04"), v.Address, v.name()))
		}
	}
	s.endSilence(s.store.Get(), silent)
}

// logSilent tells whether a device should have sent something by now. While the syslog
// server was off nobody could, so after its start each device has the whole time again.
// An alert that is open already stays open.
func (s *Server) logSilent(st *State, v *Service, a string, d logSeen, now time.Time) bool {
	limit := time.Duration(v.Syslog.Silent) * time.Hour
	if limit <= 0 || st.logMayRest(v, a) || now.Sub(d.At) <= limit {
		return false
	}
	if _, open := st.Alerts[AlertLogs+":"+a]; open {
		return true
	}
	return !slices.ContainsFunc(s.serviceStatus(), func(c proto.CTStatus) bool {
		return c.ID == v.ID && time.Duration(c.UptimeSec)*time.Second < limit
	})
}

// logMayRest tells whether nobody has to hear about the silence of an address.
func (s *State) logMayRest(v *Service, a string) bool {
	if v.Syslog.Devices[a].Quiet {
		return true
	}
	return slices.ContainsFunc(s.Services, func(x *Service) bool { return x.Address == a && !x.On })
}

// logsMoved is for an address that a service had before, or has now. Its silence means
// nothing any more, or something again.
func (s *State) logsMoved(from, name, to string) {
	v := s.serviceOf(svcSyslog)
	if v == nil || v.Syslog == nil {
		return
	}
	l := *v.Syslog
	l.Devices = maps.Clone(l.Devices)
	if l.Devices == nil {
		l.Devices = map[string]logDevice{}
	}
	if from != "" {
		l.Devices[from] = logDevice{Name: name, Quiet: true}
	}
	delete(l.Devices, to)
	v.Syslog = &l
}

func (s *Server) endSilence(st *State, silent map[string]bool) {
	for k := range st.Alerts {
		if a, ok := strings.CutPrefix(k, AlertLogs+":"); ok && !silent[a] {
			s.alertOver(AlertLogs, a)
		}
	}
}

// ---- search ----

type logQuery struct {
	From, To time.Time
	Device   string
	Level    int // the least severe one, 7 for all
	Text     string
	Max      int
}

type logLine struct {
	At     string `json:"at"` // as in the file, to ask for older ones
	Device string `json:"device"`
	Level  string `json:"level"`
	Group  string `json:"group"` // syslog's facility
	Text   string `json:"text"`
}

// Severities as rsyslog writes them, the worst first.
var logLevels = []string{"emerg", "alert", "crit", "err", "warning", "notice", "info", "debug"}

const logTime = "2006-01-02T15:04:05.000000"

// searchLogs finds lines, the newest first. until is set when it took too long: older
// days were not looked at then.
func (s *Server) searchLogs(ctx context.Context, v *Service, q logQuery) (out []logLine, until string, err error) {
	h, err := s.svc.containers()
	if err != nil {
		return nil, "", err
	}
	if !h.Running(v.ID) {
		return nil, "", errors.New("the syslog server is not running")
	}
	levels := ""
	if q.Level < 7 {
		levels = strings.Join(logLevels[:q.Level+1], " ")
	}
	at := "/root/search-" + randomHex(8)
	vars := svc.Vars{"FROM": q.From.UTC().Format(logTime), "TO": q.To.UTC().Format(logTime), "IP": q.Device, "LEVELS": levels, "TEXT": strings.Join(strings.Fields(q.Text), "\n"), "MAX": strconv.Itoa(q.Max), "OUT": at, "SECONDS_MAX": "30"}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		h.Script(ctx, v.ID, "rm -f "+at+"\n", func(string) {})
	}()
	if err := h.Script(ctx, v.ID, svc.Script(vars, "syslog-search"), func(l string) {
		if x, ok := strings.CutPrefix(l, "UNTIL "); ok {
			until = x
		}
	}); err != nil {
		return nil, "", err
	}
	var b bytes.Buffer
	if err := h.Get(ctx, v.ID, at, &b); err != nil {
		return nil, "", err
	}
	return readLogLines(&b), until, nil
}

func readLogLines(r io.Reader) []logLine {
	out := []logLine{}
	b := bufio.NewScanner(r)
	b.Buffer(nil, 1<<20)
	for b.Scan() {
		f := strings.SplitN(strings.ToValidUTF8(b.Text(), "?"), " ", 5)
		if len(f) == 5 {
			out = append(out, logLine{f[0], f[1], f[2], f[3], f[4]})
		}
	}
	return out
}

func (s *Server) logSearchQuery(r *http.Request) (q logQuery, skip int, err error) {
	f := r.URL.Query()
	q = logQuery{From: time.Unix(0, 0), To: time.Now().Add(time.Hour), Level: 7, Max: 200, Text: f.Get("text")}
	for k, t := range map[string]*time.Time{"from": &q.From, "to": &q.To} {
		if x := f.Get(k); x != "" {
			if *t, err = time.Parse(time.RFC3339Nano, x); err != nil {
				return q, 0, errors.New("the time is not valid")
			}
		}
	}
	if x := f.Get("device"); x != "" {
		ip, err := netip.ParseAddr(x)
		if err != nil {
			return q, 0, errors.New("the address of the device is not valid")
		}
		q.Device = ip.String()
	}
	if x := f.Get("level"); x != "" {
		if q.Level, err = strconv.Atoi(x); err != nil || q.Level < 0 || q.Level > 7 {
			return q, 0, errors.New("the severity must be between 0 and 7")
		}
	}
	if len(q.Text) > 500 || len(strings.Fields(q.Text)) > 10 {
		return q, 0, errors.New("search for up to 10 words")
	}
	// Lines of the same moment that the page has already.
	if x := f.Get("skip"); x != "" {
		if skip, err = strconv.Atoi(x); err != nil || skip < 0 || skip > 20000 {
			return q, 0, errors.New("the number of lines is not valid")
		}
	}
	return q, skip, nil
}

// ---- the page ----

type syslogView struct {
	*syslogService
	Open    []string     `json:"open"` // networks that may send, also when none is set
	Port    string       `json:"port"`
	TLS     string       `json:"tlsPort"`
	Wazuh   bool         `json:"wazuh"` // gets what devices send
	Senders []logSender  `json:"senders"`
	Known   []flowRouter `json:"known"`  // routers that can be told
	Looked  bool         `json:"looked"` // at who sends
}

type logSender struct {
	Address string    `json:"address"`
	Name    string    `json:"name"`
	Own     bool      `json:"own"`     // somebody chose the name here
	Service string    `json:"service"` // its ID, when it is one of this server
	Bytes   int64     `json:"bytes"`
	At      time.Time `json:"at"`
	Quiet   bool      `json:"quiet"`
	Silent  bool      `json:"silent"`
}

func (s *Server) syslogView(st *State, v *Service) *syslogView {
	x := &syslogView{syslogService: v.Syslog, Open: st.logNets(v.Syslog), Port: syslogPort, TLS: syslogTLS, Wazuh: st.wazuh() != nil, Senders: []logSender{}, Known: st.knownRouters(v.Syslog.Routers)}
	s.logs.mu.Lock()
	l := s.logs.devices
	s.logs.mu.Unlock()
	x.Looked = l != nil
	names, now := st.logNames(v.Syslog), time.Now()
	for a, d := range l {
		y := logSender{Address: a, Name: names[a], Own: v.Syslog.Devices[a].Name != "", Bytes: d.Bytes, At: d.At, Quiet: v.Syslog.Devices[a].Quiet, Silent: s.logSilent(st, v, a, d, now)}
		for _, o := range st.Services {
			if o.Address == a {
				y.Service, y.Name = o.ID, o.name()
			}
		}
		x.Senders = append(x.Senders, y)
	}
	slices.SortFunc(x.Senders, func(a, b logSender) int {
		p, _ := netip.ParseAddr(a.Address)
		q, _ := netip.ParseAddr(b.Address)
		return p.Compare(q)
	})
	return x
}

// pingSyslog sends a message to itself and looks whether it arrives in the log.
func (s *Server) pingSyslog(ctx context.Context, v *Service) error {
	return s.inService(ctx, v, svc.Vars{"SELF": v.Address}, "syslog-try")
}

// logRouter tells a MikroTik router to send its log here, or to stop that.
func (s *Server) logRouter(ctx context.Context, v *Service, login string, on bool) error {
	l := s.store.Get().switchLogin(login)
	if l == nil || l.Kind != switches.KindMikroTik {
		return errors.New("there is no such router")
	}
	return s.withSwitch(ctx, login, func(w switches.Switch) error {
		r, ok := w.(switches.LogReporter)
		if !ok {
			return errors.New("this router can't send its log")
		}
		if err := r.ReportLogs(ctx, v.Address, syslogPort, on); err != nil {
			return err
		}
		return s.store.Update(func(st *State) error {
			if x := st.service(v.ID); x != nil && x.Syslog != nil {
				f := *x.Syslog
				f.Routers = slices.DeleteFunc(slices.Clone(f.Routers), func(id string) bool { return id == login })
				if on {
					f.Routers = append(f.Routers, login)
				}
				x.Syslog = &f
			}
			return nil
		})
	})
}

func (s *Server) syslogRoutes(mux *http.ServeMux) {
	find := func(w http.ResponseWriter, r *http.Request) *Service {
		v := s.store.Get().service(r.PathValue("id"))
		if v == nil || v.Syslog == nil {
			httpError(w, http.StatusNotFound, errNoService)
			return nil
		}
		return v
	}
	mux.HandleFunc("GET /api/services/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		if v == nil {
			return
		}
		q, skip, err := s.logSearchQuery(r)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		file := r.URL.Query().Get("file") == "1"
		if file {
			q.Max = 100000
		}
		want := q.Max
		q.Max += skip + 1 // one more tells whether there are older ones
		l, until, err := s.searchLogs(r.Context(), v, q)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		l = l[min(skip, len(l)):]
		more := len(l) > want
		l = l[:min(want, len(l))]
		if !file {
			writeJSON(w, m{"lines": l, "more": more, "until": until})
			return
		}
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Log messages downloaded", nil)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="messages.log"`)
		b := bufio.NewWriter(w)
		for _, x := range l {
			fmt.Fprintf(b, "%s %s %s %s %s\n", x.At, x.Device, x.Level, x.Group, x.Text)
		}
		b.Flush()
	})
	mux.HandleFunc("PUT /api/services/{id}/senders/{address}", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in logDevice
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		in.Name = strings.Join(strings.Fields(in.Name), " ")
		if !s.save(w, func(st *State) error {
			x := st.service(v.ID)
			if x == nil || x.Syslog == nil {
				return errNoService
			}
			f := *x.Syslog
			if f.Devices = maps.Clone(f.Devices); f.Devices == nil {
				f.Devices = map[string]logDevice{}
			}
			if a := r.PathValue("address"); in == (logDevice{}) {
				delete(f.Devices, a)
			} else {
				f.Devices[a] = in
			}
			x.Syslog = &f
			return f.check(x.DiskGB)
		}) {
			return
		}
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Device of the syslog server changed", nil)
		s.lookForSilence(s.store.Get(), time.Now())
		s.svc.look()
		writeJSON(w, map[string]bool{"ok": true})
	})
}

// connectSyslog lets a service send its log to the syslog server, or ends that.
func (s *Server) connectSyslog(ctx context.Context, st *State, v *Service) error {
	in := st.logClient(v)
	if in == nil {
		in = svc.Vars{"SERVER": "", "FILES": ""}
	}
	in["PROXY"] = s.proxyURL(st)
	defer s.packages(st, v)()
	if err := s.inService(ctx, v, in, "syslog-client"); err != nil || v.State != svcReady {
		return err // the deployment records the files in the end
	}
	return s.inService(ctx, v, nil, "seal")
}
