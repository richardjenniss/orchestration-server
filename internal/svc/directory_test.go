package svc

import (
	"errors"
	"os"
	"slices"
	"testing"
)

// With a directory that ldap.sh made, such as in a container:
// ORCH_TEST_LDAP=10.77.0.10 ORCH_TEST_LDAP_NAME=… ORCH_TEST_LDAP_CA=file ORCH_TEST_LDAP_PASSWORD=… go test -run Directory
func TestDirectory(t *testing.T) {
	at := os.Getenv("ORCH_TEST_LDAP")
	if at == "" {
		t.Skip("no LDAP server to test with")
	}
	ca, err := os.ReadFile(os.Getenv("ORCH_TEST_LDAP_CA"))
	if err != nil {
		t.Fatal(err)
	}
	d := &Directory{Address: at, Name: os.Getenv("ORCH_TEST_LDAP_NAME"), Base: "dc=orch,dc=internal", CA: string(ca), Admin: os.Getenv("ORCH_TEST_LDAP_PASSWORD")}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const pw, pw2 = "First-Password-1ä", "Second-Password-2"
	d.Delete("test.user")
	d.DeleteGroup("helpdesk")
	ok(d.Ping())
	ok(d.Put(&Person{User: "test.user", First: "Zoë", Last: "Müller, Jr.", Mail: "zoe@example.org", Groups: []string{Administrators, Users}}, pw, true))
	if d.Put(&Person{User: "test.user", Last: "X"}, pw, true) == nil {
		t.Error("the same user name was accepted twice")
	}
	p, err := d.SignIn("Test.User", pw)
	ok(err)
	if p.First != "Zoë" || p.Last != "Müller, Jr." || !slices.Equal(p.Groups, []string{Administrators, Users}) {
		t.Errorf("read back %+v", p)
	}
	for _, bad := range []string{"", "wrong", pw + " "} {
		if _, err := d.SignIn("test.user", bad); !errors.Is(err, ErrPassword) {
			t.Errorf("password %q: %v", bad, err)
		}
	}
	if _, err := d.SignIn("nobody.here", pw); !errors.Is(err, ErrPassword) {
		t.Errorf("unknown user: %v", err)
	}
	ok(d.PutGroup(&Group{Name: "helpdesk", Title: "Help desk", Members: []string{"test.user"}}, true))
	ok(d.Put(&Person{User: "test.user", First: "Zoë", Last: "Smith", Groups: []string{Users, "helpdesk"}}, pw2, false))
	if _, err := d.SignIn("test.user", pw); !errors.Is(err, ErrPassword) {
		t.Errorf("the old password: %v", err)
	}
	p, err = d.SignIn("test.user", pw2)
	ok(err)
	if p.Mail != "" || !slices.Equal(p.Groups, []string{"helpdesk", Users}) {
		t.Errorf("after the change %+v", p)
	}
	ok(d.Lock("test.user", true))
	if _, err := d.SignIn("test.user", pw2); !errors.Is(err, ErrPassword) {
		t.Errorf("an account that is off: %v", err)
	}
	people, groups, err := d.List()
	ok(err)
	i := slices.IndexFunc(people, func(p *Person) bool { return p.User == "test.user" })
	if i < 0 || !people[i].Off || people[i].Locked {
		t.Errorf("the list shows %+v", people)
	}
	ok(d.Lock("test.user", false))
	for range 5 {
		d.SignIn("test.user", "wrong")
	}
	if _, err := d.SignIn("test.user", pw2); !errors.Is(err, ErrPassword) {
		t.Errorf("after five wrong passwords: %v", err)
	}
	if people, _, _ = d.List(); !people[slices.IndexFunc(people, func(p *Person) bool { return p.User == "test.user" })].Locked {
		t.Error("the list doesn't show the lock")
	}
	ok(d.Lock("test.user", false))
	_, err = d.SignIn("test.user", pw2)
	ok(err)
	ok(d.PutGroup(&Group{Name: "helpdesk", Title: "", Members: nil}, false))
	ok(d.PutService("glpi", pw))
	ok(d.PutService("glpi", pw2))
	ok(d.PutService("glpi", pw))
	s := *d
	c, err := s.dial()
	ok(err)
	ok(bind(c, d.Service("glpi"), pw))
	c.Close()
	ok(d.DeleteService("glpi"))
	ok(d.Delete("test.user"))
	_, groups, err = d.List()
	ok(err)
	for _, g := range groups {
		if slices.Contains(g.Members, "test.user") {
			t.Errorf("%s still has the deleted member", g.Name)
		}
	}
	ok(d.DeleteGroup("helpdesk"))
	if d.DeleteGroup(Users) == nil {
		t.Error("a group that the server needs was deleted")
	}
	s.CA = ""
	if s.Ping() == nil {
		t.Error("another certificate was accepted")
	}
}

func TestPasswords(t *testing.T) {
	for p, want := range map[string]bool{"short-A1": false, "alllowercaseletters": false, "Long-enough-1": false, "Long-enough-12": true, "Äöü-with-more-chars": true, "Line\nbreak-in-it-1": false} {
		if got := CheckPassword(p) == nil; got != want {
			t.Errorf("%q: %v", p, got)
		}
	}
}
