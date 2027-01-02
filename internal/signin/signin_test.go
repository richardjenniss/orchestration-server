package signin

import (
	"errors"
	"testing"
)

func TestProfile(t *testing.T) {
	c := Config{Base: "dc=orch,dc=lan", Rights: []Right{{"administrators", "Editor"}, {"readonly", "Viewer"}, {"odd", "Unknown"}}, Order: []string{"Viewer", "Editor"}}
	for _, x := range []struct {
		groups []string
		want   string
	}{
		{nil, ""},
		{[]string{"cn=readonly,ou=groups,dc=orch,dc=lan"}, "Viewer"},
		{[]string{"cn=readonly,ou=groups,dc=orch,dc=lan", "CN=Administrators,ou=groups,dc=orch,dc=lan"}, "Editor"},
		{[]string{"cn=administrators,ou=groups,dc=other"}, ""},
		{[]string{"cn=odd,ou=groups,dc=orch,dc=lan"}, ""},
	} {
		if got := c.profile(x.groups); got != x.want {
			t.Errorf("%v: %q instead of %q", x.groups, got, x.want)
		}
	}
}

func TestWithoutDirectory(t *testing.T) {
	c := Config{}
	if _, err := c.Check("rich", "password"); !errors.Is(err, ErrRefused) {
		t.Error(err)
	}
	if l, err := c.List(); err != nil || len(l) != 0 {
		t.Error(l, err)
	}
	c.Host = "ldap"
	for _, u := range []string{"", "a b", "x)(uid=*", "../x", "uid=x,dc=y"} {
		if _, err := c.Check(u, "password"); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: %v", u, err)
		}
	}
}
