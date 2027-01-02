package server

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// The MQTT broker, a Mosquitto from the packages of Debian. Sensors, buttons and
// programs send each other short messages through it. data/mqtt.sh installs it.
// Its accounts belong to this server: one for each device, one for each of our
// programs, and the local login.

const (
	mqttTLS   = "8883"
	mqttPlain = "1883" // for devices that can't do TLS, and only with their own accounts
)

// Accounts of programs that may use every topic. They work with TLS only.
const (
	mqttNodeRED = "node-red"
	mqttHome    = "home-assistant"
)

var mqttPrograms = []string{apiUser, mqttNodeRED, mqttHome}

type mqttService struct {
	Plain   bool              `json:"plain"`
	Devices []mqttDevice      `json:"devices"`
	Keys    map[string][]byte `json:"keys,omitempty"` // passwords of mqttPrograms
}

// mqttDevice is the account of a sensor, a button or another program.
type mqttDevice struct {
	Name   string   `json:"name"`
	Topics []string `json:"topics"` // empty: all of them
	// Hash is what the broker checks. It is enough to go on when the password is
	// lost, as in a backup without one.
	Hash     string    `json:"hash,omitempty"`
	Password []byte    `json:"devicePassword,omitempty"`
	Created  time.Time `json:"created"`
}

var (
	mqttNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,59}$`)
	mqttHashRE = regexp.MustCompile(`^\$7\$[0-9]{1,7}\$[A-Za-z0-9+/=]{1,100}\$[A-Za-z0-9+/=]{1,200}$`)
)

func (d *mqttDevice) check() error {
	if !mqttNameRE.MatchString(d.Name) {
		return errors.New("the name can have up to 60 letters, digits, dots, dashes and underscores")
	}
	if d.Name == svc.LocalUser || slices.Contains(mqttPrograms, d.Name) {
		return fmt.Errorf("the name %s belongs to a login of this server", d.Name)
	}
	if len(d.Topics) > 50 {
		return errors.New("a device can have up to 50 lines of topics")
	}
	for i, t := range d.Topics {
		if d.Topics[i] = strings.TrimSpace(t); !topicFilter(d.Topics[i]) {
			return fmt.Errorf("%q is not a valid topic. + stands for one level, and # at the end for everything below", t)
		}
	}
	return nil
}

// topicFilter tells whether a broker takes this to choose topics.
func topicFilter(t string) bool {
	if t == "" || len(t) > 500 || !utf8.ValidString(t) || strings.ContainsFunc(t, func(r rune) bool { return r < 32 || r == 127 }) {
		return false
	}
	l := strings.Split(t, "/")
	for i, x := range l {
		if strings.Contains(x, "+") && x != "+" || strings.Contains(x, "#") && (x != "#" || i != len(l)-1) {
			return false
		}
	}
	return true
}

func (q *mqttService) check() error {
	if q == nil || len(q.Devices) > 1000 {
		return errors.New("the settings of the MQTT broker are damaged")
	}
	for i := range q.Devices {
		d := &q.Devices[i]
		if err := d.check(); err != nil {
			return err
		}
		if !mqttHashRE.MatchString(d.Hash) || slices.ContainsFunc(q.Devices[:i], func(x mqttDevice) bool { return x.Name == d.Name }) {
			return errors.New("the settings of the MQTT broker are damaged")
		}
	}
	return nil
}

// mqttHash is a password the way Mosquitto keeps it.
func mqttHash(password string, salt []byte) (string, error) {
	const n = 20000
	k, err := pbkdf2.Key(sha512.New, password, salt, n, sha512.Size)
	if err != nil {
		return "", err
	}
	b := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("$7$%d$%s$%s", n, b(salt), b(k)), nil
}

func (v *Service) mqttDevice(name string) *mqttDevice {
	i := slices.IndexFunc(v.MQTT.Devices, func(d mqttDevice) bool { return d.Name == name })
	if i < 0 {
		return nil
	}
	return &v.MQTT.Devices[i]
}

// setDevices replaces the list, because others may still read the old one.
func (v *Service) setDevices(l []mqttDevice) {
	q := *v.MQTT
	q.Devices = l
	v.MQTT = &q
}

// withoutSecrets keeps what the broker needs to know its devices again.
func (q *mqttService) withoutSecrets() *mqttService {
	x := &mqttService{Plain: q.Plain, Devices: slices.Clone(q.Devices)}
	for i := range x.Devices {
		x.Devices[i].Password = nil
	}
	return x
}

func (s *State) mqtt() *Service { return s.ready(svcMQTT) }

// mqttLogin is how one of mqttPrograms reaches the broker by its name.
func (s *State) mqttLogin(user string) (*mqttLogin, error) {
	v := s.mqtt()
	if v == nil {
		return nil, nil
	}
	pw, err := s.unseal(v.MQTT.Keys[user])
	if err != nil {
		return nil, err
	}
	return &mqttLogin{s.fqdn(v), user, pw}, nil
}

type mqttLogin struct{ Host, User, Password string }

// mqttBroker is how this server itself reaches its broker, over TLS. ok is false
// when there is none, or it does not run. The password changes when the broker
// comes back from a backup, so ask again before each connection.
func (s *Server) mqttBroker() (addr, user, password string, ca []byte, ok bool) {
	st := s.store.Get()
	v := st.mqtt()
	if v == nil || !v.On || st.ServiceCA == nil || !s.svc.running(v.ID) {
		return "", "", "", nil, false
	}
	pw, err := st.unseal(v.MQTT.Keys[apiUser])
	if err != nil || pw == "" {
		return "", "", "", nil, false
	}
	return net.JoinHostPort(v.Address, mqttTLS), apiUser, pw, []byte(st.ServiceCA.Cert), true
}

// mqttSetup are the variables of mqtt-setup.sh: the accounts, and what each may do.
func (s *State) mqttSetup(v *Service) (svc.Vars, error) {
	var all, devices, rights, own strings.Builder
	program := func(user string, sealed []byte) error {
		pw, err := s.unseal(sealed)
		if err != nil {
			return err
		}
		// Always the same for the same password, so that nothing changes without a reason.
		m := hmac.New(sha256.New, s.ServiceKey)
		m.Write([]byte(v.ID + "\n" + user + "\n" + pw))
		hash, err := mqttHash(pw, m.Sum(nil)[:12])
		if err != nil {
			return err
		}
		fmt.Fprintf(&all, "%s:%s\n", user, hash)
		fmt.Fprintf(&rights, "user %s\ntopic readwrite #\ntopic read $SYS/#\n\n", user)
		return nil
	}
	err := program(v.App.User, v.App.Password)
	for _, u := range mqttPrograms {
		err = errors.Join(err, program(u, v.MQTT.Keys[u]))
	}
	if err != nil {
		return nil, err
	}
	for _, d := range v.MQTT.Devices {
		fmt.Fprintf(&devices, "%s:%s\n", d.Name, d.Hash)
		fmt.Fprintf(&own, "user %s\n", d.Name)
		for _, t := range d.Topics {
			fmt.Fprintf(&own, "topic readwrite %s\n", t)
		}
		if len(d.Topics) == 0 {
			own.WriteString("topic readwrite #\n")
		}
		own.WriteString("\n")
	}
	pw, err := s.unseal(v.MQTT.Keys[apiUser])
	if err != nil {
		return nil, err
	}
	plain := ""
	if v.MQTT.Plain {
		plain = mqttPlain
	}
	return svc.Vars{"USERS": all.String() + devices.String(), "RIGHTS": rights.String() + own.String(), "DEVICES": devices.String(), "DEVICE_RIGHTS": own.String(), "PLAIN": plain, "TLS": mqttTLS,
		"NAME": s.fqdn(v), "USER": apiUser, "PASSWORD": pw}, nil
}

// pingMQTT sends a message through the broker and waits for it.
func (s *Server) pingMQTT(ctx context.Context, st *State, v *Service) error {
	in, err := st.mqttSetup(v)
	if err != nil {
		return err
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(v.Address, mqttTLS))
	if err != nil {
		return err
	}
	c.Close()
	return s.inService(ctx, v, svc.Vars{"NAME": in["NAME"], "TLS": mqttTLS, "USER": in["USER"], "PASSWORD": in["PASSWORD"]}, "mqtt-try")
}

// ---- what the web interface shows ----

type mqttView struct {
	Plain   bool             `json:"plain"`
	TLS     string           `json:"tlsPort"`
	Port    string           `json:"plainPort"`
	Devices []mqttDeviceView `json:"devices"`
	// Programs of this server that use the broker already.
	NodeRED bool `json:"nodeRed"`
	Home    bool `json:"home"`
}

type mqttDeviceView struct {
	Name    string    `json:"name"`
	Topics  []string  `json:"topics"`
	Known   bool      `json:"known"` // the password can be shown
	Created time.Time `json:"created"`
}

func (s *State) mqttView(v *Service) *mqttView {
	x := &mqttView{Plain: v.MQTT.Plain, TLS: mqttTLS, Port: mqttPlain, Devices: []mqttDeviceView{}, NodeRED: s.ready(svcNodeRED) != nil, Home: s.ready(svcHome) != nil}
	for _, d := range v.MQTT.Devices {
		pw, err := s.unseal(d.Password)
		x.Devices = append(x.Devices, mqttDeviceView{d.Name, append([]string{}, d.Topics...), err == nil && pw != "", d.Created})
	}
	slices.SortFunc(x.Devices, func(a, b mqttDeviceView) int { return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return x
}

// mqttSeen is what the log of the broker says about its visitors.
type mqttSeen struct {
	Devices map[string]mqttVisit `json:"devices"` // by account
	Refused []mqttVisit          `json:"refused"` // the newest first
}

type mqttVisit struct {
	At      time.Time `json:"at"`
	Address string    `json:"address"`
	On      bool      `json:"on"`
}

var (
	mqttOpenRE   = regexp.MustCompile(`^(\d+): New connection from ([0-9a-fA-F.:]+):\d+ on port (\d+)\.`)
	mqttInRE     = regexp.MustCompile(`^(\d+): New client connected from ([0-9a-fA-F.:]+):(\d+) as (.*) \(.*u'([^']*)'\)\.`)
	mqttOutRE    = regexp.MustCompile(`^(\d+): Client (.*?) (?:\[[^\]]*\] )?(?:disconnected|closed its connection|has exceeded timeout|already connected)`)
	mqttRefuseRE = regexp.MustCompile(`^(\d+): Client (?:<unknown>|.*) (?:\[([0-9a-fA-F.:]+):\d+\] )?disconnected, not authori[sz]ed\.`)
)

// readVisits goes through the lines of the log, oldest first.
func readVisits(lines []string) mqttSeen {
	out := mqttSeen{Devices: map[string]mqttVisit{}, Refused: []mqttVisit{}}
	who := map[string]string{} // account by the name that the client gave itself
	last := ""
	at := func(s string) time.Time {
		var n int64
		fmt.Sscan(s, &n)
		return time.Unix(n, 0)
	}
	for _, l := range lines {
		if m := mqttOpenRE.FindStringSubmatch(l); m != nil {
			last = m[2]
		} else if m := mqttInRE.FindStringSubmatch(l); m != nil {
			who[m[4]] = m[5]
			out.Devices[m[5]] = mqttVisit{at(m[1]), m[2], true}
		} else if m := mqttRefuseRE.FindStringSubmatch(l); m != nil {
			if a := cmp.Or(m[2], last); a != "" {
				out.Refused = slices.DeleteFunc(out.Refused, func(x mqttVisit) bool { return x.Address == a })
				out.Refused = append([]mqttVisit{{At: at(m[1]), Address: a}}, out.Refused...)
			}
		} else if m := mqttOutRE.FindStringSubmatch(l); m != nil {
			if x, ok := out.Devices[who[m[2]]]; ok {
				x.On, x.At = false, at(m[1])
				out.Devices[who[m[2]]] = x
			}
		}
	}
	out.Refused = out.Refused[:min(len(out.Refused), 10)]
	return out
}

func (s *Server) mqttRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	find := func(w http.ResponseWriter, r *http.Request) *Service {
		v := s.store.Get().service(r.PathValue("id"))
		if v == nil || v.Kind != svcMQTT {
			httpError(w, http.StatusNotFound, errNoService)
			return nil
		}
		return v
	}
	noDevice := errors.New("there is no such device")
	// with changes the list of devices of a broker.
	with := func(w http.ResponseWriter, id string, f func(st *State, v *Service, l []mqttDevice) ([]mqttDevice, error)) bool {
		return s.save(w, func(st *State) error {
			v := st.service(id)
			if v == nil {
				return errNoService
			}
			l, err := f(st, v, slices.Clone(v.MQTT.Devices))
			if err != nil {
				return err
			}
			v.setDevices(l)
			return v.MQTT.check()
		})
	}
	// give sets a password, or a random one.
	give := func(st *State, d *mqttDevice, password string) (string, error) {
		if password == "" {
			password = newPassword()
		} else if err := svc.CheckPassword(password); err != nil {
			return "", err
		}
		salt := make([]byte, 12)
		rand.Read(salt)
		var err, serr error
		d.Hash, err = mqttHash(password, salt)
		d.Password, serr = st.seal(password)
		return password, errors.Join(err, serr)
	}
	mux.HandleFunc("POST /api/services/{id}/devices", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct {
			Name     string   `json:"name"`
			Topics   []string `json:"topics"`
			Password string   `json:"password"` // empty: a random one
		}
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		pw := ""
		if !with(w, v.ID, func(st *State, v *Service, l []mqttDevice) ([]mqttDevice, error) {
			d := mqttDevice{Name: strings.TrimSpace(in.Name), Topics: in.Topics, Created: time.Now()}
			if err := d.check(); err != nil {
				return nil, err
			}
			if v.mqttDevice(d.Name) != nil {
				return nil, fmt.Errorf("there is a device with the name %s already", d.Name)
			}
			var err error
			pw, err = give(st, &d, in.Password)
			return append(l, d), err
		}) {
			return
		}
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Device "+strings.TrimSpace(in.Name)+" added to the MQTT broker", nil)
		s.svc.forget(v.ID)
		writeJSON(w, map[string]string{"user": strings.TrimSpace(in.Name), "password": pw})
	})
	mux.HandleFunc("PUT /api/services/{id}/devices/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, name := find(w, r), r.PathValue("name")
		var in struct {
			Topics   []string `json:"topics"`
			Renew    bool     `json:"renew"` // another password
			Password string   `json:"password"`
		}
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		pw := ""
		if !with(w, v.ID, func(st *State, v *Service, l []mqttDevice) ([]mqttDevice, error) {
			i := slices.IndexFunc(l, func(d mqttDevice) bool { return d.Name == name })
			if i < 0 {
				return nil, noDevice
			}
			if in.Renew {
				var err error
				pw, err = give(st, &l[i], in.Password)
				return l, err
			}
			l[i].Topics = in.Topics
			return l, l[i].check()
		}) {
			return
		}
		what := "Topics of the MQTT device " + name + " changed"
		if in.Renew {
			what = "Password of the MQTT device " + name + " changed"
		}
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, what, nil)
		s.svc.forget(v.ID)
		writeJSON(w, map[string]string{"user": name, "password": pw})
	})
	mux.HandleFunc("DELETE /api/services/{id}/devices/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, name := find(w, r), r.PathValue("name")
		if v == nil || !with(w, v.ID, func(_ *State, v *Service, l []mqttDevice) ([]mqttDevice, error) {
			if v.mqttDevice(name) == nil {
				return nil, noDevice
			}
			return slices.DeleteFunc(l, func(d mqttDevice) bool { return d.Name == name }), nil
		}) {
			return
		}
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Device "+name+" removed from the MQTT broker", nil)
		s.svc.forget(v.ID)
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/services/{id}/devices/{name}/login", func(w http.ResponseWriter, r *http.Request) {
		v, name := find(w, r), r.PathValue("name")
		var in struct{ Password string }
		if v == nil || !readJSON(w, r, &in) || !s.confirm(w, r, in.Password) {
			return
		}
		d := v.mqttDevice(name)
		if d == nil {
			httpError(w, http.StatusNotFound, noDevice)
			return
		}
		pw, err := s.store.Get().unseal(d.Password)
		if err == nil && pw == "" {
			err = errSealed
		}
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Show the password of the MQTT device "+name, err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"user": name, "password": pw})
	})
	mux.HandleFunc("GET /api/services/{id}/visits", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		if v == nil {
			return
		}
		var l []string
		h, err := s.svc.containers()
		if err == nil {
			err = h.Script(r.Context(), v.ID, svc.Script(nil, "mqtt-log"), func(x string) { l = append(l, x) })
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, readVisits(l))
	})
}
