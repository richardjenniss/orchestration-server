package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the system has no time zones of its own
)

// Kinds of alerts. Each can be turned on or off for email.
const (
	AlertBackup   = "backup"   // a scheduled backup failed
	AlertStorage  = "storage"  // a storage is nearly full
	AlertDrive    = "drive"    // a drive is failing
	AlertNetwork  = "network"  // a network link is at its limit for minutes
	AlertVirus    = "virus"    // a scan found something
	AlertFirmware = "firmware" // the firmware or hardware of a machine needs attention
	AlertInternet = "internet" // the internet or DNS stopped working, see reach.go
	AlertPower    = "power"    // a power cut, or a UPS that needs attention
	AlertClimate  = "climate"  // a measured value is outside its limits
	AlertSmoke    = "smoke"    // smoke, gas or water
	AlertZabbix   = "zabbix"   // Zabbix found a problem, or does not work itself
	// What the rules of sensors report, see sensorrules.go.
	AlertDoor   = "door"
	AlertMotion = "motion"
	AlertButton = "button"
	AlertBadge  = "badge"
	AlertServer = "server" // a Windows Server differs from its template
	AlertSensor = "sensor" // a sensor is silent, or its battery is nearly empty

	AlertMaintenance = "maintenance" // maintenance is late, or something is wrong there
	AlertLogs        = "logs"        // a device sends no log messages any more
	AlertVuln        = "vulns"       // a machine has a flaw that is urgent, or its system gets no updates any more
)

var alertKinds = []string{AlertBackup, AlertStorage, AlertDrive, AlertNetwork, AlertVirus, AlertFirmware, AlertInternet, AlertPower, AlertClimate, AlertSmoke, AlertZabbix, AlertDoor, AlertMotion, AlertButton, AlertBadge, AlertSensor, AlertServer, AlertMaintenance, AlertLogs, AlertVuln}

// How the connection to the mail server is protected.
const (
	MailSTARTTLS = "starttls"
	MailTLS      = "tls"
	MailPlain    = "none"
)

// MailSettings says how to send email and about what.
type MailSettings struct {
	Server   string   `json:"server"`
	Port     int      `json:"port"`
	Security string   `json:"security"`
	AnyCert  bool     `json:"anyCert"` // accept a certificate that can't be checked
	User     string   `json:"user"`
	Password string   `json:"password,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	Events   []string `json:"events"` // of alertKinds
	// StorageLimit counts only until the alert settings have one, see storageLimit.
	StorageLimit int `json:"storageLimit"`
}

const defaultStorageLimit = 90

func (m *MailSettings) validate() error {
	m.Server, m.User = strings.TrimSpace(m.Server), strings.TrimSpace(m.User)
	if !hostRE.MatchString(m.Server) {
		return errors.New("the mail server must be a name or an IPv4 address")
	}
	if m.Port < 1 || m.Port > 65535 {
		return errors.New("the port must be between 1 and 65535")
	}
	if m.Security != MailSTARTTLS && m.Security != MailTLS && m.Security != MailPlain {
		return errors.New("choose how the connection is encrypted")
	}
	if strings.ContainsAny(m.User+m.Password, "\r\n\x00") || len(m.User) > 256 || len(m.Password) > 1024 {
		return errors.New("the user or password is not valid")
	}
	if m.User == "" {
		m.Password = ""
	}
	a, err := mailAddress(m.From)
	if err != nil {
		return fmt.Errorf("the sender: %w", err)
	}
	m.From = a
	if len(m.To) == 0 || len(m.To) > 20 {
		return errors.New("enter between 1 and 20 recipients")
	}
	for i, t := range m.To {
		if m.To[i], err = mailAddress(t); err != nil {
			return err
		}
	}
	m.Events = slices.DeleteFunc(slices.Clone(m.Events), func(k string) bool { return !slices.Contains(alertKinds, k) })
	if m.StorageLimit < 50 || m.StorageLimit > 99 {
		return errors.New("the limit for a storage must be between 50 and 99 percent")
	}
	return nil
}

func mailAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || strings.ContainsAny(s, "<>\r\n ") {
		return "", fmt.Errorf("%q is not an email address", clip(s, 100))
	}
	return s, nil
}

// loginAuth is the old LOGIN method, which Microsoft's servers still prefer.
type loginAuth struct{ user, password string }

func (a loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }
func (a loginAuth) Next(ask []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if strings.HasPrefix(strings.ToLower(string(ask)), "user") {
		return []byte(a.user), nil
	}
	return []byte(a.password), nil
}

// sendMail delivers one message. Its errors are for the administrator.
func sendMail(ctx context.Context, m *MailSettings, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	addr := net.JoinHostPort(m.Server, strconv.Itoa(m.Port))
	tc := &tls.Config{ServerName: m.Server, InsecureSkipVerify: m.AnyCert}
	conn, err := (&net.Dialer{Timeout: 20 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		var dns *net.DNSError
		if errors.As(err, &dns) {
			return fmt.Errorf("the name %s was not found. This server needs a way to the internet or to your mail server", m.Server)
		}
		return fmt.Errorf("the mail server at %s does not answer", addr)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	certErr := func(err error) error {
		var ce *tls.CertificateVerificationError
		if errors.As(err, &ce) {
			return fmt.Errorf("the certificate of the mail server can't be trusted: %v", ce.Err)
		}
		return fmt.Errorf("the encrypted connection failed: %w", err)
	}
	if m.Security == MailTLS {
		t := tls.Client(conn, tc)
		if err := t.HandshakeContext(ctx); err != nil {
			return certErr(err)
		}
		conn = t
	}
	c, err := smtp.NewClient(conn, m.Server)
	if err != nil {
		return fmt.Errorf("the mail server gave no usable answer. Check the port and the encryption: %w", err)
	}
	defer c.Close()
	host, _ := os.Hostname()
	if !hostRE.MatchString(host) {
		host = "localhost"
	}
	if err := c.Hello(host); err != nil {
		return fmt.Errorf("the mail server refused the connection: %w", err)
	}
	if m.Security == MailSTARTTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the mail server does not offer STARTTLS on this port")
		}
		if err := c.StartTLS(tc); err != nil {
			return certErr(err)
		}
	}
	if m.User != "" {
		ok, methods := c.Extension("AUTH")
		if !ok {
			return errors.New("the mail server does not accept a user and password on this port. Leave the user empty or change the encryption")
		}
		var auth smtp.Auth = loginAuth{m.User, m.Password}
		if l := strings.Fields(strings.ToUpper(methods)); slices.Contains(l, "PLAIN") {
			auth = plainAuth{m.User, m.Password}
		}
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("the mail server refused the user or password: %w", err)
		}
	}
	if err := c.Mail(m.From); err != nil {
		return fmt.Errorf("the mail server refused the sender %s: %w", m.From, err)
	}
	for _, t := range m.To {
		if err := c.Rcpt(t); err != nil {
			return fmt.Errorf("the mail server refused the recipient %s: %w", t, err)
		}
	}
	w, err := c.Data()
	if err == nil {
		if _, err = w.Write(msg); err == nil {
			err = w.Close()
		}
	}
	if err != nil {
		return fmt.Errorf("the mail server refused the message: %w", err)
	}
	c.Quit()
	return nil
}

// plainAuth is like the one of net/smtp, which refuses connections without
// encryption. Here the administrator has chosen that.
type plainAuth struct{ user, password string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.password), nil
}
func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected question from the mail server")
	}
	return nil, nil
}

func mailMessage(m *MailSettings, subject, text string, now time.Time) []byte {
	subject = strings.Join(strings.Fields(subject), " ")
	domain := m.From[strings.LastIndexByte(m.From, '@')+1:]
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: Orchestration Server <%s>\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\n", m.From, strings.Join(m.To, ", "),
		mime.QEncoding.Encode("utf-8", subject), now.Format(time.RFC1123Z), randomHex(16), domain)
	b.WriteString("Auto-Submitted: auto-generated\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	q := quotedprintable.NewWriter(&b)
	q.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")))
	q.Close()
	return b.Bytes()
}

// mailRetries are the waits between the tries to deliver a message.
var mailRetries = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

// email sends a message in the background.
func (s *Server) email(subject, text string) { s.emailWhile(subject, text, nil) }

// emailWhile gives up on a message that could not be sent yet when it is no longer true.
func (s *Server) emailWhile(subject, text string, still func() bool) {
	m := s.store.Get().Mail
	if m == nil {
		return
	}
	st := s.store.Get()
	text += fmt.Sprintf("\n\n-- \nOrchestration Server, https://%s\n%s\n", st.Settings.IP(), time.Now().In(st.zone()).Format("2006-01-02 15:04 MST"))
	msg := mailMessage(m, subject, text, time.Now().In(st.zone()))
	go func() {
		for i := 0; ; i++ {
			err := errors.New("email was turned off")
			if m := s.store.Get().Mail; m != nil {
				err = sendMail(s.ctx, m, msg)
			}
			if err == nil {
				s.events.add(s.ctx, 0, "Email sent: "+subject, nil)
				return
			}
			if i == 0 || i == len(mailRetries) {
				s.events.add(s.ctx, 0, "Send email: "+subject, err)
			}
			if i == len(mailRetries) || s.store.Get().Mail == nil {
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(mailRetries[i]):
			}
			if still != nil && !still() {
				return
			}
		}
	}()
}

// alert tells the administrator by email about a problem, if that kind is
// wanted. The same key is mailed once, until alertOver. An empty key is always
// mailed. client is 0 for the server itself.
func (s *Server) alert(kind, key string, client int, subject, text string) {
	if !s.openAlert(kind, key, time.Now()) {
		return
	}
	st := s.store.Get()
	if c := st.client(client); c != nil {
		text = fmt.Sprintf("Client %d (%s)\n\n%s", c.ID, c.Name, text)
	}
	s.noteAlert(kind, key, client, subject, time.Time{})
	s.printEvent(kind, subject, text)
	s.raise(kind, key, client, subject, time.Now())
	if !st.wantsMail(kind) {
		return
	}
	s.email(subject, text)
}

// alertSince is for a problem on the server that began earlier and is reported
// when it ends too. Its email is not sent any more once it is over.
func (s *Server) alertSince(kind, key string, since time.Time, subject, text string) {
	if !s.openAlert(kind, key, since) {
		return
	}
	s.noteAlert(kind, key, 0, subject, since)
	s.raise(kind, key, 0, subject, since)
	if s.printEvent(kind, subject, text); s.store.Get().wantsMail(kind) {
		s.emailWhile(subject, text, func() bool {
			t, open := s.store.Get().Alerts[kind+":"+key]
			return open && t.Equal(since)
		})
	}
}

// storageLimit is how full a storage may get, in percent.
func (s *State) storageLimit() int {
	if s.Notify != nil && s.Notify.StorageLimit != 0 {
		return s.Notify.StorageLimit
	}
	if s.Mail != nil {
		return s.Mail.StorageLimit
	}
	return defaultStorageLimit
}

func (s *State) wantsMail(kind string) bool {
	return s.Mail != nil && slices.Contains(s.Mail.Events, kind)
}

// openAlert remembers a problem. It says no when it was known already.
func (s *Server) openAlert(kind, key string, since time.Time) bool {
	st := s.store.Get()
	if key != "" {
		key = kind + ":" + key
		if _, open := st.Alerts[key]; open {
			return false
		}
		err := s.store.Update(func(st *State) error {
			if _, open := st.Alerts[key]; open {
				return errors.New("known")
			}
			if st.Alerts == nil {
				st.Alerts = map[string]time.Time{}
			}
			st.Alerts[key] = since
			return nil
		})
		if err != nil {
			return false
		}
	}
	return true
}

// alertOver lets the same problem be reported again.
func (s *Server) alertOver(kind, key string) {
	s.timeline.over("alert:"+kind+":"+key, time.Now(), "")
	key = kind + ":" + key
	if _, open := s.store.Get().Alerts[key]; open {
		s.store.Update(func(st *State) error {
			delete(st.Alerts, key)
			st.settled(key, time.Now())
			return nil
		})
		s.kickNotify()
	}
}

// watchStorages reports storages that fill up.
func (s *Server) watchStorages() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.checkStorageSpace()
	}
}

func (s *Server) checkStorageSpace() {
	st := s.store.Get()
	limit := st.storageLimit()
	for _, x := range st.Storages {
		l := s.storage.Live(x.ID)
		if !l.Online || l.Total == 0 {
			continue
		}
		used := int((l.Total - min(l.Free, l.Total)) * 100 / l.Total)
		if used >= limit {
			s.alert(AlertStorage, x.ID, 0, "Storage "+x.Name+" is nearly full",
				fmt.Sprintf("Storage %q is %d%% full. %s of %s are free.\n\nBackups fail when there is no space left.", x.Name, used, sizeText(l.Free), sizeText(l.Total)))
		} else if used < limit-2 {
			s.alertOver(AlertStorage, x.ID)
		}
	}
	for _, p := range st.Pools {
		l := s.poolLive(p.ID)
		if used := int(max(l.Percent, l.Meta)); used >= limit {
			s.alert(AlertStorage, p.ID, 0, "Thin storage "+p.Name+" is nearly full",
				fmt.Sprintf("Thin storage %q is %d%% full, of %s.\n\nWhen there is no space left, the VMs with disks on it stop. New copies of root images are refused from %d%% on.", p.Name, used, sizeText(l.Total), fullAt))
		} else if l.Online && used < limit-2 {
			s.alertOver(AlertStorage, p.ID)
		}
	}
}

type mailView struct {
	MailSettings
	HasPassword bool `json:"hasPassword"`
}

func (m *MailSettings) view() *mailView {
	if m == nil {
		return nil
	}
	v := &mailView{*m, m.Password != ""}
	v.Password = ""
	return v
}

func (s *Server) readMail(w http.ResponseWriter, r *http.Request) *MailSettings {
	var in MailSettings
	if !readJSON(w, r, &in) {
		return nil
	}
	// An empty password means "keep it", but only for the same account.
	if old := s.store.Get().Mail; old != nil && in.Password == "" && in.User == old.User && in.Server == old.Server {
		in.Password = old.Password
	}
	if err := in.validate(); err != nil {
		httpError(w, http.StatusBadRequest, err)
		return nil
	}
	return &in
}

func (s *Server) mailRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("PUT /api/mail", func(w http.ResponseWriter, r *http.Request) {
		if in := s.readMail(w, r); in != nil && s.save(w, func(st *State) error { st.Mail = in; return nil }) {
			s.events.add(r.Context(), 0, "Email settings saved", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/mail", func(w http.ResponseWriter, r *http.Request) {
		if s.save(w, func(st *State) error { st.Mail = nil; return nil }) {
			s.events.add(r.Context(), 0, "Email turned off", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/mail/test", func(w http.ResponseWriter, r *http.Request) {
		in := s.readMail(w, r)
		if in == nil {
			return
		}
		now := time.Now().In(s.store.Get().zone())
		err := sendMail(r.Context(), in, mailMessage(in, "Test from your orchestration server", "Email works. This is how problems will be reported.\n", now))
		s.events.add(r.Context(), 0, "Send test email", err)
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/clock", s.handleClock)
}

// ---- the clock ----

// zone is the time zone of schedules and emails. The server itself runs in UTC.
func (s *State) zone() *time.Location {
	if z, err := time.LoadLocation(s.TimeZone); err == nil && s.TimeZone != "Local" {
		return z
	}
	return time.UTC
}

// handleClock sets the time zone and, if asked to, the clock. A server without
// internet has no other way to learn the time.
func (s *Server) handleClock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Zone string `json:"zone"`
		Time int64  `json:"time"` // milliseconds, 0 to leave the clock alone

		Servers *[]string `json:"servers"` // time servers, null to leave them alone
	}
	if !readJSON(w, r, &in) {
		return
	}
	if _, err := time.LoadLocation(in.Zone); err != nil || in.Zone == "" || in.Zone == "Local" {
		httpError(w, http.StatusBadRequest, errors.New("the time zone is not known"))
		return
	}
	var servers []string
	if in.Servers != nil {
		var err error
		if servers, err = checkTimeServers(*in.Servers); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
	}
	if in.Time != 0 {
		t := time.UnixMilli(in.Time)
		if t.Year() < 2026 || t.Year() > 2100 {
			httpError(w, http.StatusBadRequest, errors.New("the clock of your computer is wrong"))
			return
		}
		_, err := s.sys.run("date", "-u", "-s", "@"+strconv.FormatInt(t.Unix(), 10))
		s.events.add(r.Context(), 0, "Set the clock", err)
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		if _, err := s.sys.run("hwclock", "--systohc", "--utc"); err != nil {
			log.Print("hwclock: ", err)
		}
	}
	if s.save(w, func(st *State) error {
		st.TimeZone = in.Zone
		if in.Servers != nil {
			st.TimeServers = servers
		}
		st.resetDue()
		return nil
	}) {
		writeJSON(w, map[string]bool{"ok": true})
	}
}

// openAlerts are the keys of a kind that are still a problem.
func (s *State) openAlerts(kind string) []string {
	var out []string
	for k := range maps.Keys(s.Alerts) {
		if x, ok := strings.CutPrefix(k, kind+":"); ok {
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return out
}
