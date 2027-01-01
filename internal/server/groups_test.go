package server

import (
	"slices"
	"testing"
)

func TestGroups(t *testing.T) {
	s := newState()
	for i := range 4 {
		s.Clients = append(s.Clients, &Client{ID: 103 - i})
	}
	a := &Group{Name: "  Class   room ", Clients: []int{102, 100, 102}}
	if err := s.putGroup(a); err != nil || a.Name != "Class room" || !slices.Equal(a.Clients, []int{100, 102}) {
		t.Fatal(err, a)
	}
	b := &Group{Name: "Office", Clients: []int{100, 101}}
	if err := s.putGroup(b); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []*Group{{Name: " "}, {Name: "office"}, {Name: "x", Clients: []int{7}}, {ID: "g00000000", Name: "y"}} {
		if s.putGroup(bad) == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	ids := func(x Targets) (out []int) {
		for _, c := range s.targets(x) {
			out = append(out, c.ID)
		}
		return
	}
	all := Targets{Groups: []string{a.ID, b.ID, b.ID}, Clients: []int{103, 100}}
	if err := s.checkTargets(&all); err != nil || len(all.Groups) != 2 || !slices.Equal(ids(all), []int{100, 101, 102, 103}) {
		t.Errorf("%v %+v %v", err, all, ids(all))
	}
	if s.checkTargets(&Targets{}) == nil || s.checkTargets(&Targets{Groups: []string{"g1"}}) == nil || s.checkTargets(&Targets{Clients: []int{9}}) == nil {
		t.Error("wrong targets were accepted")
	}
	s.leaveGroups(100)
	if !slices.Equal(ids(Targets{Groups: []string{a.ID, "gone"}}), []int{102}) || s.checkGroups() != nil {
		t.Error("a deleted client stayed in its group")
	}
	s.Clients = nil
	if s.checkGroups() == nil {
		t.Error("a group with unknown clients was accepted")
	}
}
