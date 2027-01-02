package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// Who may use the web interface. Without an LDAP server that is the first
// administrator, who has only a password. With one, people sign in with their
// own accounts, and a box on the page lets the first administrator in.

// account is who a session belongs to. The zero value is the first administrator.
type account struct {
	User     string // of the LDAP server
	Name     string // of the person
	ReadOnly bool   // may look at everything but secrets
	// Technician may only fill in the forms of the maintenance. Together with ReadOnly both count.
	Technician bool
}

// mayOnly says why this account can't use an address, or nothing.
func (a account) mayOnly(r *http.Request) error {
	switch {
	case !a.ReadOnly && !a.Technician || a.ReadOnly && readOnlyRoute(r) || a.Technician && technicianRoute(r):
		return nil
	case a.ReadOnly:
		return errors.New("your account may only look. Someone in the group Administrators can do this")
	}
	return errors.New("your account is for the forms of the maintenance only. Someone in the group Administrators can do this")
}

// account of a request, also when its session has ended.
func (a *sessions) account(r *http.Request) account {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return account{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.who[c.Value]
}

// drop ends the sessions of one person, or with an empty name of everybody from
// the LDAP server.
func (a *sessions) drop(user string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, x := range a.who {
		if x.User != "" && (user == "" || x.User == user) {
			delete(a.m, k)
			delete(a.view, k)
			delete(a.who, k)
		}
	}
}

func peer(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

var errNotAllowed = errors.New("this account may not use this server. It must be in the group Administrators, Technicians or Read only")

func (s *Server) ldapSignIn(r *http.Request, user, password string) (account, error) {
	user = strings.ToLower(strings.TrimSpace(user))
	d, err := s.store.Get().directory()
	if err != nil {
		return account{}, err
	}
	a, err := roleOf(d.SignIn(user, password))
	if errors.Is(err, svc.ErrDown) {
		// Without the details, as nobody is signed in yet.
		return a, fmt.Errorf("%w. Tick \"Local login\" and use the password of this server", svc.ErrDown)
	}
	s.auth.result(err == nil)
	if err != nil {
		if len(user) > 64 {
			user = user[:64]
		}
		s.events.add(by(r.Context(), fmt.Sprintf("%q", user)), 0, "Sign-in", fmt.Errorf("%w, from %s", err, peer(r)))
	}
	return a, err
}

func roleOf(p *svc.Person, err error) (account, error) {
	switch {
	case err != nil:
		return account{}, err
	}
	a := account{User: p.User, Name: strings.TrimSpace(p.First + " " + p.Last)}
	if slices.Contains(p.Groups, svc.Administrators) {
		return a, nil
	}
	a.ReadOnly, a.Technician = slices.Contains(p.Groups, svc.ReadOnly), slices.Contains(p.Groups, svc.Technicians)
	if !a.ReadOnly && !a.Technician {
		return account{}, errNotAllowed
	}
	return a, nil
}

// ldapState remembers for a moment whether the LDAP server answers, because
// the page asks before anybody signs in.
type ldapState struct {
	mu   sync.Mutex
	at   time.Time
	down bool
}

func (s *Server) ldapDown() bool {
	x := &s.ldapUp
	x.mu.Lock()
	defer x.mu.Unlock()
	if time.Since(x.at) > 5*time.Second {
		d, err := s.store.Get().directory()
		if err == nil {
			err = d.Ping()
		}
		x.at, x.down = time.Now(), err != nil
	}
	return x.down
}

// confirm asks somebody who is signed in for the password once more, before
// saved secrets are shown.
func (s *Server) confirm(w http.ResponseWriter, r *http.Request, password string) bool {
	if isLocal(r) {
		return true
	}
	if s.auth.throttled() {
		httpError(w, http.StatusTooManyRequests, errors.New("too many attempts. Wait a few seconds and try again"))
		return false
	}
	var err error
	if who := s.auth.account(r); who.User != "" {
		d, derr := s.store.Get().directory()
		if err = derr; err == nil {
			_, err = d.SignIn(who.User, password)
		}
		if errors.Is(err, svc.ErrDown) {
			httpError(w, http.StatusServiceUnavailable, fmt.Errorf("%w. Sign out, and sign in with \"Local login\"", err))
			return false
		}
	} else if bcrypt.CompareHashAndPassword([]byte(s.store.Get().AdminHash), []byte(password)) != nil {
		err = errors.New("wrong password")
	}
	s.auth.result(err == nil)
	if err != nil {
		httpError(w, http.StatusForbidden, err)
		return false
	}
	return true
}

// readOnlyRE are the addresses that somebody in the group Read only can use.
// What holds passwords or keys, and every console and terminal, is not in it.
var readOnlyRE = regexp.MustCompile(`^/api/(state|session|backup-tests/[^/]+/picture|tasks(/[^/]+(/file)?)?|clients/[0-9]+/(history|backups|windows/jobs/[^/]+)|clients/-?[0-9]+/usage|drives|usb-drives|keyboards|images/[^/]+/[0-9]+/backups|template-backups/[^/]+|templates/catalog/[^/]+|nettests(/[^/]+)?|timeline|measure/history|incidents(/[^/]+)?|maintenance(/equipment/[^/]+/(entries|csv)|/pictures/[^/]+)?|network/(history|leases|map)|screens/[^/]+|sensors|server/history|storages/[^/]+/files|printer-models|reports/[^/]+|windows/(catalog|drivers|images)|services|services/ca|service-backups|zabbix/[^/]+(/[0-9]+)?|directory|desktops/checks|vulns(/machines/[^/]+)?)$`)

// technicianRE are the addresses for the group Technicians, and technicianWrites those
// that change something.
var (
	technicianRE     = regexp.MustCompile(`^/api/(session|maintenance(/equipment/[^/]+/(entries|csv)|/pictures/[^/]+)?|reports/maintenance-[^/]+)$`)
	technicianWrites = regexp.MustCompile(`^/api/maintenance/(entries(/[^/]+(/pictures)?)?|equipment/[^/]+/strings/[^/]+/replace)$`)
)

func technicianRoute(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet:
		return technicianRE.MatchString(r.URL.Path)
	case http.MethodPost, http.MethodPut:
		return r.URL.Path == "/api/logout" || technicianWrites.MatchString(r.URL.Path)
	}
	return false
}

func readOnlyRoute(r *http.Request) bool {
	if r.URL.Path == "/api/logout" {
		return true
	}
	return r.Method == http.MethodGet && readOnlyRE.MatchString(r.URL.Path)
}

// ---- users and groups ----

func (s *Server) directoryRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	open := func(w http.ResponseWriter) *svc.Directory {
		st := s.store.Get()
		d, err := st.directory()
		if err == nil && st.ldap() == nil {
			err = errors.New("the LDAP server is not ready yet")
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return nil
		}
		return d
	}
	// done records a change and answers.
	done := func(w http.ResponseWriter, r *http.Request, what string, err error) {
		s.events.add(r.Context(), 0, what, err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	}
	self := func(w http.ResponseWriter, r *http.Request, what string) bool {
		if s.auth.account(r).User != r.PathValue("user") {
			return false
		}
		httpError(w, http.StatusConflict, fmt.Errorf("this is the account you are signed in with, so you can't %s. Sign in with another one, or with \"Local login\"", what))
		return true
	}
	mux.HandleFunc("GET /api/directory", func(w http.ResponseWriter, r *http.Request) {
		st := s.store.Get()
		out := map[string]any{"ready": st.ldap() != nil, "signIn": st.LDAPSignIn, "people": []any{}, "groups": []any{}, "minPassword": svc.MinPassword}
		if l := st.serviceOf(svcLDAP); l != nil {
			out["service"] = l.ID
		}
		if l := st.ldap(); l != nil {
			out["service"], out["base"], out["fqdn"], out["address"] = l.ID, l.LDAP.Base, st.fqdn(l), l.Address
			d, err := st.directory()
			if err == nil {
				var p []*svc.Person
				var g []*svc.Group
				if p, g, err = d.List(); err == nil {
					out["people"], out["groups"] = p, g
				}
			}
			out["error"] = errText(err)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("PUT /api/directory/people/{user}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			First, Last, Mail, Password string
			Groups                      []string
			New                         bool
		}
		if !readJSON(w, r, &in) {
			return
		}
		user := r.PathValue("user")
		if !in.New && !slices.Contains(in.Groups, svc.Administrators) && self(w, r, "take it out of the group Administrators") {
			return
		}
		d := open(w)
		if d == nil {
			return
		}
		what := "Save the user " + user
		if in.New {
			what = "Add the user " + user
		} else if in.Password != "" {
			what += " with a new password"
		}
		err := d.Put(&svc.Person{User: user, First: in.First, Last: in.Last, Mail: in.Mail, Groups: in.Groups}, in.Password, in.New)
		if err == nil && s.auth.account(r).User != user {
			s.auth.drop(user) // the rights may be others now
		}
		done(w, r, what, err)
	})
	mux.HandleFunc("PUT /api/directory/people/{user}/off", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Off bool }
		if !readJSON(w, r, &in) || in.Off && self(w, r, "lock it") {
			return
		}
		d := open(w)
		if d == nil {
			return
		}
		what := "Unlock the user "
		if in.Off {
			what = "Lock the user "
		}
		err := d.Lock(r.PathValue("user"), in.Off)
		if err == nil && in.Off {
			s.auth.drop(r.PathValue("user"))
		}
		done(w, r, what+r.PathValue("user"), err)
	})
	mux.HandleFunc("DELETE /api/directory/people/{user}", func(w http.ResponseWriter, r *http.Request) {
		if self(w, r, "delete it") {
			return
		}
		if d := open(w); d != nil {
			err := d.Delete(r.PathValue("user"))
			if err == nil {
				s.auth.drop(r.PathValue("user"))
			}
			done(w, r, "Delete the user "+r.PathValue("user"), err)
		}
	})
	mux.HandleFunc("PUT /api/directory/groups/{name}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Title   string
			Members []string
			New     bool
		}
		if !readJSON(w, r, &in) {
			return
		}
		name := r.PathValue("name")
		if me := s.auth.account(r).User; me != "" && name == svc.Administrators && !slices.Contains(in.Members, me) {
			httpError(w, http.StatusConflict, errors.New("you are signed in with an account of this group, so you can't take yourself out of it"))
			return
		}
		if d := open(w); d != nil {
			err := d.PutGroup(&svc.Group{Name: name, Title: in.Title, Members: in.Members}, in.New)
			if err == nil && (name == svc.Administrators || name == svc.ReadOnly || name == svc.Technicians) {
				s.dropOthers(r)
			}
			done(w, r, "Save the group "+name, err)
		}
	})
	mux.HandleFunc("DELETE /api/directory/groups/{name}", func(w http.ResponseWriter, r *http.Request) {
		if d := open(w); d != nil {
			done(w, r, "Delete the group "+r.PathValue("name"), d.DeleteGroup(r.PathValue("name")))
		}
	})
	// Turning the sign-in with LDAP on needs an account that works.
	mux.HandleFunc("PUT /api/directory/sign-in", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			On             bool
			User, Password string
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.On {
			d := open(w)
			if d == nil {
				return
			}
			a, err := roleOf(d.SignIn(strings.ToLower(strings.TrimSpace(in.User)), in.Password))
			if err == nil && (a.ReadOnly || a.Technician) {
				err = errors.New("test it with an account of the group Administrators")
			}
			if err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		if s.save(w, func(st *State) error { st.LDAPSignIn = in.On; return nil }) {
			if !in.On {
				s.dropOthers(r)
			}
			what := "Sign-in with LDAP turned off"
			if in.On {
				what = "Sign-in with LDAP turned on"
			}
			s.events.add(r.Context(), 0, what, nil)
			writeJSON(w, ok)
		}
	})
}

// dropOthers ends the sessions of all people from the LDAP server but the one
// who makes this request.
func (s *Server) dropOthers(r *http.Request) {
	me := s.auth.account(r).User
	s.auth.mu.Lock()
	var l []string
	for _, x := range s.auth.who {
		if x.User != "" && x.User != me {
			l = append(l, x.User)
		}
	}
	s.auth.mu.Unlock()
	for _, u := range l {
		s.auth.drop(u)
	}
}
