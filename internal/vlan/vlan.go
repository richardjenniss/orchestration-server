// Package vlan puts the network adapters of VMs and containers into a VLAN. The
// bridge does it at the port: frames leave the machine tagged, and the VM or
// container gets them without the tag. It can't see or change its VLAN.
package vlan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Untagged is the VLAN that the bridge itself uses for frames without a tag, the
// normal network. Linux gives it to every new port.
const Untagged = 1

// Check says whether a number can be the VLAN of an adapter. 0 is none.
func Check(id int) error {
	if id < 0 || id > 4094 {
		return errors.New("a VLAN is a number from 2 to 4094, or empty for none")
	}
	if id == Untagged {
		return errors.New("VLAN 1 is what switches call the network without a tag. Leave the VLAN empty for that")
	}
	return nil
}

// Filter makes a bridge keep VLANs apart. It can be repeated.
func Filter(ctx context.Context, bridge string) error {
	p := "/sys/class/net/" + bridge + "/bridge/vlan_filtering"
	if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) == "1" {
		return nil
	}
	return run(ctx, "ip", "link", "set", "dev", bridge, "type", "bridge", "vlan_filtering", "1")
}

// Sync lets the real adapters of all such bridges carry the VLANs that the other
// ports are in, and no others. It does nothing when that is the case already.
func Sync(ctx context.Context) error {
	l, _ := filepath.Glob("/sys/class/net/*/bridge/vlan_filtering")
	l = slices.DeleteFunc(l, func(p string) bool { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) != "1" })
	if len(l) == 0 {
		return nil
	}
	all, err := show(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range l {
		var ports, uplinks []string
		brif, _ := os.ReadDir(strings.TrimSuffix(p, "bridge/vlan_filtering") + "brif")
		for _, e := range brif {
			if _, err := os.Stat("/sys/class/net/" + e.Name() + "/device"); err == nil {
				uplinks = append(uplinks, e.Name())
			} else {
				ports = append(ports, e.Name())
			}
		}
		for _, c := range changes(all, ports, uplinks) {
			errs = append(errs, run(ctx, "bridge", c...))
		}
	}
	return errors.Join(errs...)
}

// Access puts a port of a bridge, the host's end of the cable to a VM or
// container, into one VLAN. Frames that carry a tag already are dropped. 0 is
// the normal network. Filter comes before it, and Sync after it.
func Access(ctx context.Context, port string, id int) error {
	if err := Check(id); err != nil {
		return err
	}
	if id == 0 {
		id = Untagged
	}
	all, err := show(ctx)
	if err != nil {
		return err
	}
	for _, v := range all[port] {
		if v != id {
			if err := run(ctx, "bridge", "vlan", "del", "dev", port, "vid", strconv.Itoa(v)); err != nil {
				return err
			}
		}
	}
	return run(ctx, "bridge", "vlan", "add", "dev", port, "vid", strconv.Itoa(id), "pvid", "untagged")
}

// Script does what Access does for a port that was just made, as a shell script.
func Script(port string, id int) string {
	if id == 0 {
		id = Untagged
	}
	return fmt.Sprintf("bridge vlan del dev %[1]s vid 1-4094\nexec bridge vlan add dev %[1]s vid %[2]d pvid untagged\n", port, id)
}

// changes are the commands that Sync runs.
func changes(all map[string][]int, ports, uplinks []string) [][]string {
	want := []int{}
	for _, p := range ports {
		for _, v := range all[p] {
			if v != Untagged && !slices.Contains(want, v) {
				want = append(want, v)
			}
		}
	}
	slices.Sort(want)
	var out [][]string
	for _, u := range uplinks {
		for _, v := range all[u] {
			if v != Untagged && !slices.Contains(want, v) {
				out = append(out, []string{"vlan", "del", "dev", u, "vid", strconv.Itoa(v)})
			}
		}
		for _, v := range want {
			if !slices.Contains(all[u], v) {
				out = append(out, []string{"vlan", "add", "dev", u, "vid", strconv.Itoa(v)})
			}
		}
	}
	return out
}

// show lists the VLANs of every port.
func show(ctx context.Context) (map[string][]int, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "bridge", "-j", "vlan", "show").Output()
	if err != nil {
		return nil, fmt.Errorf("the VLANs of the network bridge can't be read: %w", err)
	}
	return parse(b)
}

func parse(b []byte) (map[string][]int, error) {
	var in []struct {
		Name  string `json:"ifname"`
		VLANs []struct {
			ID  int `json:"vlan"`
			End int `json:"vlanEnd"`
		} `json:"vlans"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	out := map[string][]int{}
	for _, p := range in {
		for _, v := range p.VLANs {
			for n := v.ID; n <= max(v.ID, v.End); n++ {
				out[p.Name] = append(out[p.Name], n)
			}
		}
	}
	return out, nil
}

func run(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if out, err := trace.Command(ctx, name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
