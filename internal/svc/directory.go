package svc

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-ldap/ldap/v3"
)

// Directory is an LDAP server that this server deployed.
type Directory struct {
	Address string // where it is, so that it also works while DNS does not
	Name    string // in its certificate
	Base    string
	CA      string // PEM
	Admin   string // password of cn=admin
}

// Person is a user of the directory.
type Person struct {
	User   string   `json:"user"`
	First  string   `json:"first"`
	Last   string   `json:"last"`
	Mail   string   `json:"mail"`
	Groups []string `json:"groups"` // names
	Locked bool     `json:"locked"` // after too many wrong passwords
	Off    bool     `json:"off"`    // by an administrator
}

// Group is a group of the directory.
type Group struct {
	Name    string   `json:"name"`
	Title   string   `json:"title"`
	Members []string `json:"members"`
	Fixed   bool     `json:"fixed"` // this server needs it
}

// Groups that every directory has. The server's own sign-in uses the first three.
const (
	Administrators = "administrators"
	ReadOnly       = "readonly"
	Technicians    = "technicians"
	Users          = "users"
)

// MinPassword is what the benchmark asks for.
const MinPassword = 14

const (
	firstID = 20000
	// forever is how the password policy marks an account that only an
	// administrator can unlock.
	forever = "000001010000Z"
)

var (
	userRE  = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,30}$`)
	groupRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)
	mailRE  = regexp.MustCompile(`^[^\s@<>]+@[^\s@<>]+$`)

	// ErrPassword says that the user name or the password is wrong.
	ErrPassword = errors.New("wrong user name or password")
	// ErrDown says that the directory can't be asked.
	ErrDown = errors.New("the LDAP server does not answer")
)

// GroupName tells whether a group can have this name.
func GroupName(n string) bool { return groupRE.MatchString(n) }

// BaseOf makes the name of a directory from a DNS domain.
func BaseOf(domain string) string { return "dc=" + strings.ReplaceAll(domain, ".", ",dc=") }

// CheckPassword is asked before anything is sent, because the directory's own
// administrator stands above its rules.
func CheckPassword(p string) error {
	kinds := 0
	other := func(r rune) bool { return !unicode.IsLower(r) && !unicode.IsUpper(r) && !unicode.IsDigit(r) }
	for _, f := range []func(r rune) bool{unicode.IsLower, unicode.IsUpper, unicode.IsDigit, other} {
		if strings.ContainsFunc(p, f) {
			kinds++
		}
	}
	switch {
	case len([]rune(p)) < MinPassword || kinds < 3:
		return fmt.Errorf("the password needs at least %d characters and three of these: small letters, capital letters, digits, other characters", MinPassword)
	case len(p) > 128 || strings.ContainsFunc(p, func(r rune) bool { return r < 32 || r == 127 }):
		return errors.New("the password can have up to 128 characters, and no line breaks")
	}
	return nil
}

func (d *Directory) dial() (*ldap.Conn, error) {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(d.CA))
	c, err := ldap.DialURL("ldaps://"+net.JoinHostPort(d.Address, "636"), ldap.DialWithTLSConfig(&tls.Config{RootCAs: pool, ServerName: d.Name, MinVersion: tls.VersionTLS12}), ldap.DialWithDialer(&net.Dialer{Timeout: 4 * time.Second}))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDown, err)
	}
	c.SetTimeout(10 * time.Second)
	return c, nil
}

// bind signs in and tells a wrong password from a server that is down.
func bind(c *ldap.Conn, dn, password string) error {
	if password == "" { // LDAP would take this for an anonymous sign-in
		return ErrPassword
	}
	err := c.Bind(dn, password)
	switch {
	case err == nil:
		return nil
	case ldap.IsErrorAnyOf(err, ldap.LDAPResultInvalidCredentials, ldap.LDAPResultNoSuchObject, ldap.LDAPResultInappropriateAuthentication, ldap.LDAPResultUnwillingToPerform):
		return ErrPassword
	}
	return fmt.Errorf("%w: %v", ErrDown, err)
}

func (d *Directory) open() (*ldap.Conn, error) {
	c, err := d.dial()
	if err != nil {
		return nil, err
	}
	if err := bind(c, "cn=admin,"+d.Base, d.Admin); err != nil {
		c.Close()
		if errors.Is(err, ErrPassword) {
			err = errors.New("the LDAP server refuses the saved password of its administrator")
		}
		return nil, err
	}
	return c, nil
}

// Ping tells whether the directory answers. It needs no password.
func (d *Directory) Ping() error {
	c, err := d.dial()
	if err != nil {
		return err
	}
	return c.Close()
}

func (d *Directory) person(user string) string {
	return "uid=" + ldap.EscapeDN(user) + ",ou=people," + d.Base
}
func (d *Directory) group(name string) string {
	return "cn=" + ldap.EscapeDN(name) + ",ou=groups," + d.Base
}

// Service is the name that a service signs in with to look up people.
func (d *Directory) Service(name string) string {
	return "cn=" + ldap.EscapeDN(name) + ",ou=services," + d.Base
}

// SignIn checks a password and returns the person with the groups.
func (d *Directory) SignIn(user, password string) (*Person, error) {
	user = strings.ToLower(strings.TrimSpace(user))
	if !userRE.MatchString(user) {
		return nil, ErrPassword
	}
	c, err := d.dial()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := bind(c, d.person(user), password); err != nil {
		return nil, err
	}
	r, err := c.Search(ldap.NewSearchRequest(d.person(user), ldap.ScopeBaseObject, ldap.NeverDerefAliases, 1, 10, false, "(objectClass=posixAccount)", personAttrs, nil))
	if err != nil || len(r.Entries) != 1 {
		return nil, fmt.Errorf("%w: the account can't be read", ErrDown)
	}
	return d.readPerson(r.Entries[0]), nil
}

var personAttrs = []string{"uid", "givenName", "sn", "mail", "memberOf", "pwdAccountLockedTime"}

func (d *Directory) readPerson(e *ldap.Entry) *Person {
	p := &Person{User: e.GetAttributeValue("uid"), First: e.GetAttributeValue("givenName"), Last: e.GetAttributeValue("sn"), Mail: e.GetAttributeValue("mail"), Groups: []string{}}
	t := e.GetAttributeValue("pwdAccountLockedTime")
	p.Off, p.Locked = t == forever, t != "" && t != forever
	for _, g := range e.GetAttributeValues("memberOf") {
		if n := firstValue(g); n != "" {
			p.Groups = append(p.Groups, n)
		}
	}
	slices.Sort(p.Groups)
	return p
}

func firstValue(dn string) string {
	x, err := ldap.ParseDN(dn)
	if err != nil || len(x.RDNs) == 0 || len(x.RDNs[0].Attributes) == 0 {
		return ""
	}
	return x.RDNs[0].Attributes[0].Value
}

// List returns everybody and all groups.
func (d *Directory) List() (people []*Person, groups []*Group, err error) {
	c, err := d.open()
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	people, groups = []*Person{}, []*Group{}
	r, err := c.SearchWithPaging(ldap.NewSearchRequest("ou=people,"+d.Base, ldap.ScopeSingleLevel, ldap.NeverDerefAliases, 0, 30, false, "(objectClass=posixAccount)", personAttrs, nil), 500)
	if err != nil {
		return nil, nil, plain(err)
	}
	for _, e := range r.Entries {
		people = append(people, d.readPerson(e))
	}
	r, err = c.SearchWithPaging(ldap.NewSearchRequest("ou=groups,"+d.Base, ldap.ScopeSingleLevel, ldap.NeverDerefAliases, 0, 30, false, "(objectClass=groupOfMembers)", []string{"cn", "description", "member"}, nil), 500)
	if err != nil {
		return nil, nil, plain(err)
	}
	for _, e := range r.Entries {
		g := &Group{Name: e.GetAttributeValue("cn"), Title: e.GetAttributeValue("description"), Members: []string{}}
		g.Fixed = fixedGroup(g.Name)
		for _, m := range e.GetAttributeValues("member") {
			if n := firstValue(m); n != "" {
				g.Members = append(g.Members, n)
			}
		}
		slices.Sort(g.Members)
		groups = append(groups, g)
	}
	slices.SortFunc(people, func(a, b *Person) int { return strings.Compare(a.User, b.User) })
	slices.SortFunc(groups, func(a, b *Group) int { return strings.Compare(a.Name, b.Name) })
	return people, groups, nil
}

func fixedGroup(n string) bool {
	return n == Administrators || n == ReadOnly || n == Technicians || n == Users
}

func plain(err error) error {
	switch {
	case err == nil:
		return nil
	case ldap.IsErrorWithCode(err, ldap.LDAPResultEntryAlreadyExists), ldap.IsErrorWithCode(err, ldap.LDAPResultConstraintViolation):
		return errors.New("that name is used already")
	case ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject):
		return errors.New("that entry does not exist any more")
	case ldap.IsErrorWithCode(err, ldap.ErrorNetwork):
		return ErrDown
	}
	return fmt.Errorf("the LDAP server refused it: %w", err)
}

// Check cleans up what somebody typed.
func (p *Person) Check() error {
	p.User, p.First, p.Last, p.Mail = strings.ToLower(strings.TrimSpace(p.User)), strings.TrimSpace(p.First), strings.TrimSpace(p.Last), strings.TrimSpace(p.Mail)
	switch {
	case !userRE.MatchString(p.User):
		return errors.New("the user name can have up to 31 small letters, digits, dots, dashes and underscores, and starts with a letter")
	case slices.Contains(reserved, p.User):
		return fmt.Errorf("the user name %q is taken by Linux or by a local login", p.User)
	case p.Last == "" || len(p.First+p.Last) > 120:
		return errors.New("enter the last name")
	case p.Mail != "" && !mailRE.MatchString(p.Mail):
		return errors.New("the email address is not valid")
	}
	return nil
}

// LocalUser is the saved local login of every container.
const LocalUser = "localadmin"

// reserved names would be hidden by an account that each Linux has itself.
var reserved = []string{"root", "admin", LocalUser, "daemon", "bin", "sys", "sync", "games", "man", "lp", "mail", "news", "uucp", "proxy", "www-data", "backup", "list", "irc", "nobody", "sshd", "sssd", "openldap", "mysql", "messagebus", "syslog", "ntp"}

func (p *Person) full() string { return strings.TrimSpace(p.First + " " + p.Last) }

// next finds a free number for a new account or group.
func (d *Directory) next(c *ldap.Conn, ou, attr string) (string, error) {
	r, err := c.SearchWithPaging(ldap.NewSearchRequest("ou="+ou+","+d.Base, ldap.ScopeSingleLevel, ldap.NeverDerefAliases, 0, 30, false, "("+attr+"=*)", []string{attr}, nil), 500)
	if err != nil {
		return "", plain(err)
	}
	n := firstID - 1
	for _, e := range r.Entries {
		if x, err := strconv.Atoi(e.GetAttributeValue(attr)); err == nil {
			n = max(n, x)
		}
	}
	return strconv.Itoa(n + 1), nil
}

func (d *Directory) setPassword(c *ldap.Conn, dn, password string) error {
	// With the extended operation the directory makes the hash itself.
	_, err := c.PasswordModify(ldap.NewPasswordModifyRequest(dn, "", password))
	return plain(err)
}

// Put adds a person, or changes the one with this user name. An empty password
// keeps the old one.
func (d *Directory) Put(p *Person, password string, isNew bool) error {
	if err := p.Check(); err != nil {
		return err
	}
	if password != "" || isNew {
		if err := CheckPassword(password); err != nil {
			return err
		}
	}
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	dn, optional := d.person(p.User), func(s string) []string {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	if isNew {
		id, err := d.next(c, "people", "uidNumber")
		if err != nil {
			return err
		}
		a := ldap.NewAddRequest(dn, nil)
		for k, v := range map[string][]string{"objectClass": {"inetOrgPerson", "posixAccount"}, "uid": {p.User}, "cn": {p.full()}, "sn": {p.Last}, "givenName": optional(p.First), "mail": optional(p.Mail),
			"uidNumber": {id}, "gidNumber": {"20002"}, "homeDirectory": {"/home/" + p.User}, "loginShell": {"/bin/bash"}} {
			if v != nil {
				a.Attribute(k, v)
			}
		}
		if err := c.Add(a); err != nil {
			return plain(err)
		}
	} else {
		m := ldap.NewModifyRequest(dn, nil)
		m.Replace("cn", []string{p.full()})
		m.Replace("sn", []string{p.Last})
		m.Replace("givenName", optional(p.First))
		m.Replace("mail", optional(p.Mail))
		if err := c.Modify(m); err != nil {
			return plain(err)
		}
	}
	err = func() error {
		if password != "" {
			if err := d.setPassword(c, dn, password); err != nil {
				return err
			}
		}
		return d.setGroups(c, dn, p.Groups)
	}()
	if err != nil && isNew {
		c.Del(ldap.NewDelRequest(dn, nil))
	}
	return err
}

func (d *Directory) setGroups(c *ldap.Conn, dn string, want []string) error {
	r, err := c.Search(ldap.NewSearchRequest("ou=groups,"+d.Base, ldap.ScopeSingleLevel, ldap.NeverDerefAliases, 0, 30, false, "(member="+ldap.EscapeFilter(dn)+")", []string{"cn"}, nil))
	if err != nil {
		return plain(err)
	}
	var have []string
	for _, e := range r.Entries {
		have = append(have, e.GetAttributeValue("cn"))
	}
	for _, g := range want {
		if !slices.Contains(have, g) {
			m := ldap.NewModifyRequest(d.group(g), nil)
			m.Add("member", []string{dn})
			if err := c.Modify(m); err != nil {
				return plain(err)
			}
		}
	}
	for _, g := range have {
		if !slices.Contains(want, g) {
			m := ldap.NewModifyRequest(d.group(g), nil)
			m.Delete("member", []string{dn})
			if err := c.Modify(m); err != nil {
				return plain(err)
			}
		}
	}
	return nil
}

// Lock switches an account off or on. On also forgives wrong passwords.
func (d *Directory) Lock(user string, off bool) error {
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	m := ldap.NewModifyRequest(d.person(user), nil)
	if off {
		m.Replace("pwdAccountLockedTime", []string{forever})
	} else {
		m.Replace("pwdAccountLockedTime", nil)
	}
	return plain(c.Modify(m))
}

// Delete removes a person. The groups forget it by themselves.
func (d *Directory) Delete(user string) error {
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	return plain(c.Del(ldap.NewDelRequest(d.person(user), nil)))
}

// PutGroup adds a group or changes its title and members.
func (d *Directory) PutGroup(g *Group, isNew bool) error {
	g.Name, g.Title = strings.ToLower(strings.TrimSpace(g.Name)), strings.TrimSpace(g.Title)
	if !groupRE.MatchString(g.Name) || isNew && slices.Contains(append([]string{"sudo", "adm", "sshusers", "sugroup", "ssl-cert", "staff", "shadow"}, reserved...), g.Name) {
		return errors.New("the name of the group can have up to 31 small letters, digits, dashes and underscores, and can't be one that Linux uses itself")
	}
	if len(g.Title) > 100 {
		return errors.New("the title is too long")
	}
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	var title, members []string
	if g.Title != "" {
		title = []string{g.Title}
	}
	for _, u := range g.Members {
		if !userRE.MatchString(u) {
			return errors.New("a member is not valid")
		}
		members = append(members, d.person(u))
	}
	if isNew {
		id, err := d.next(c, "groups", "gidNumber")
		if err != nil {
			return err
		}
		a := ldap.NewAddRequest(d.group(g.Name), nil)
		a.Attribute("objectClass", []string{"groupOfMembers", "posixGroup"})
		a.Attribute("cn", []string{g.Name})
		a.Attribute("gidNumber", []string{id})
		if title != nil {
			a.Attribute("description", title)
		}
		if members != nil {
			a.Attribute("member", members)
		}
		return plain(c.Add(a))
	}
	m := ldap.NewModifyRequest(d.group(g.Name), nil)
	m.Replace("description", title)
	m.Replace("member", members)
	return plain(c.Modify(m))
}

// DeleteGroup removes a group, but not its members.
func (d *Directory) DeleteGroup(name string) error {
	if fixedGroup(name) {
		return errors.New("this server needs the group")
	}
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	return plain(c.Del(ldap.NewDelRequest(d.group(name), nil)))
}

// PutService makes the account that a service looks people up with, or gives it
// another password.
func (d *Directory) PutService(name, password string) error {
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	dn := d.Service(name)
	a := ldap.NewAddRequest(dn, nil)
	a.Attribute("objectClass", []string{"applicationProcess", "simpleSecurityObject"})
	a.Attribute("cn", []string{name})
	a.Attribute("userPassword", []string{"{none}"})
	if err := c.Add(a); err != nil && !ldap.IsErrorWithCode(err, ldap.LDAPResultEntryAlreadyExists) {
		return plain(err)
	}
	return d.setPassword(c, dn, password)
}

// DeleteService removes the account of a service.
func (d *Directory) DeleteService(name string) error {
	c, err := d.open()
	if err != nil {
		return err
	}
	defer c.Close()
	err = c.Del(ldap.NewDelRequest(d.Service(name), nil))
	if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
		err = nil
	}
	return plain(err)
}
