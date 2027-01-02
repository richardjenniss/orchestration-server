package vlan

import (
	"fmt"
	"testing"
)

func TestChanges(t *testing.T) {
	// As "bridge -j vlan show" of iproute2 prints it.
	all, err := parse([]byte(`[{"ifname":"br0","vlans":[{"vlan":1,"flags":["PVID","Egress Untagged"]}]},
		{"ifname":"enp1s0","vlans":[{"vlan":1,"flags":["PVID","Egress Untagged"]},{"vlan":30,"vlanEnd":32}]},
		{"ifname":"orchtap0","vlans":[{"vlan":20,"flags":["PVID","Egress Untagged"]}]},
		{"ifname":"orchtap1","vlans":[{"vlan":1,"flags":["PVID","Egress Untagged"]}]},
		{"ifname":"ct1","vlans":[{"vlan":31,"flags":["PVID","Egress Untagged"]}]},
		{"ifname":"elsewhere","vlans":[{"vlan":99}]}]`))
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(changes(all, []string{"orchtap0", "orchtap1", "ct1"}, []string{"enp1s0"}))
	if want := "[[vlan del dev enp1s0 vid 30] [vlan del dev enp1s0 vid 32] [vlan add dev enp1s0 vid 20]]"; got != want {
		t.Error(got)
	}
	all["enp1s0"] = []int{1, 20, 31}
	if l := changes(all, []string{"orchtap0", "ct1"}, []string{"enp1s0"}); len(l) != 0 {
		t.Error("nothing should change:", l)
	}
}

func TestCheck(t *testing.T) {
	for id, ok := range map[int]bool{0: true, 1: false, 2: true, 4094: true, 4095: false, -1: false} {
		if (Check(id) == nil) != ok {
			t.Error(id)
		}
	}
}
