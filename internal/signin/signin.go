// Package signin lets a program in a container of the server check people with the
// LDAP server, for programs that can't do that by themselves. cmd/orch-signin is
// the program around it.
package signin

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// Config is what the server writes into the container.
type Config struct {
	Host     string  `json:"host"`
	Base     string  `json:"base"`
	User     string  `json:"user"` // DN of the service's own account
	Password string  `json:"password"`
	CA       string  `json:"ca"` // file with the authorities
	Rights   []Right `json:"rights"`
	// Order has the profiles from the least to the most. Somebody in several
	// groups gets the most.
	Order []string `json:"order"`
}

// Right gives the members of a group a profile in the program.
type Right struct {
	Group   string `json:"group"`
	Profile string `json:"profile"`
}

// Person is somebody who may use the program.
type Person struct {
	User    string `json:"user"`
	Name    string `json:"name"`
	Profile string `json:"profile"`
}

var (
	ErrRefused = errors.New("unknown user, wrong password, or no right to use this")
	ErrDown    = errors.New("the LDAP server does not answer")
)

// off is how the directory marks an account that an administrator switched off.
const off = "000001010000Z"

var userRE = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,30}$`)

// Load reads the file of the server. Without an LDAP server there is an empty one.
func Load(name string) (*Config, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) dial() (*ldap.Conn, error) {
	pem, err := os.ReadFile(c.CA)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	l, err := ldap.DialURL("ldaps://"+net.JoinHostPort(c.Host, "636"), ldap.DialWithTLSConfig(&tls.Config{RootCAs: pool, ServerName: c.Host, MinVersion: tls.VersionTLS12}), ldap.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDown, err)
	}
	l.SetTimeout(10 * time.Second)
	return l, nil
}

func bind(l *ldap.Conn, dn, password string) error {
	if password == "" { // LDAP would take this for an anonymous sign-in
		return ErrRefused
	}
	err := l.Bind(dn, password)
	if ldap.IsErrorAnyOf(err, ldap.LDAPResultInvalidCredentials, ldap.LDAPResultNoSuchObject, ldap.LDAPResultInappropriateAuthentication, ldap.LDAPResultUnwillingToPerform) {
		return ErrRefused
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDown, err)
	}
	return nil
}

// Check tells who has this name and password.
func (c *Config) Check(user, password string) (*Person, error) {
	user = strings.ToLower(strings.TrimSpace(user))
	if c.Host == "" || !userRE.MatchString(user) {
		return nil, ErrRefused
	}
	l, err := c.dial()
	if err != nil {
		return nil, err
	}
	err = bind(l, "uid="+ldap.EscapeDN(user)+",ou=people,"+c.Base, password)
	l.Close()
	if err != nil {
		return nil, err
	}
	return c.Find(user)
}

// Find looks somebody up who signed in before.
func (c *Config) Find(user string) (*Person, error) {
	if c.Host == "" || !userRE.MatchString(user) {
		return nil, ErrRefused
	}
	all, err := c.list("(&(objectClass=posixAccount)(uid=" + ldap.EscapeFilter(user) + "))")
	if err != nil {
		return nil, err
	}
	if len(all) != 1 || all[0].User != user {
		return nil, ErrRefused
	}
	return &all[0], nil
}

// List has everybody who may use the program.
func (c *Config) List() ([]Person, error) {
	if c.Host == "" {
		return []Person{}, nil
	}
	return c.list("(objectClass=posixAccount)")
}

func (c *Config) list(filter string) ([]Person, error) {
	l, err := c.dial()
	if err != nil {
		return nil, err
	}
	defer l.Close()
	if err := bind(l, c.User, c.Password); err != nil {
		if errors.Is(err, ErrRefused) { // that is about us, not about the person
			err = fmt.Errorf("%w: it refuses the account of this service", ErrDown)
		}
		return nil, err
	}
	r, err := l.SearchWithPaging(ldap.NewSearchRequest("ou=people,"+c.Base, ldap.ScopeSingleLevel, ldap.NeverDerefAliases, 0, 15, false, filter,
		[]string{"uid", "cn", "givenName", "sn", "memberOf", "pwdAccountLockedTime"}, nil), 500)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDown, err)
	}
	out := []Person{}
	for _, e := range r.Entries {
		if e.GetAttributeValue("pwdAccountLockedTime") == off {
			continue
		}
		p := Person{User: e.GetAttributeValue("uid"), Name: strings.TrimSpace(e.GetAttributeValue("givenName") + " " + e.GetAttributeValue("sn"))}
		if p.Name == "" {
			p.Name = p.User
		}
		if p.Profile = c.profile(e.GetAttributeValues("memberOf")); p.Profile != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// profile is the most that somebody gets from these groups.
func (c *Config) profile(groups []string) string {
	best := -1
	for _, r := range c.Rights {
		dn := "cn=" + r.Group + ",ou=groups," + c.Base
		if slices.ContainsFunc(groups, func(g string) bool { return strings.EqualFold(g, dn) }) {
			best = max(best, slices.Index(c.Order, r.Profile))
		}
	}
	if best < 0 {
		return ""
	}
	return c.Order[best]
}
