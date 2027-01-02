package agent

import (
	"errors"
	"os"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/nettest"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// flowSource says what Linux calls an adapter that NetFlow watches. The one of a VM
// is a network device of ours, so nothing in the VM has to help.
func (a *Agent) flowSource(s proto.FlowSource) (string, error) {
	if s.Guest == "" {
		nic, err := nettest.ByMAC(s.MAC)
		if err == nil && strings.TrimSpace(readFile("/sys/class/net/"+nic+"/operstate")) == "down" {
			err = errors.New("no cable is connected")
		}
		return nic, err
	}
	for _, v := range a.vms.running() {
		if v.vmID != s.VM {
			continue
		}
		v.mu.Lock()
		nics := v.cfg.NICs
		v.mu.Unlock()
		for i, n := range nics {
			if strings.EqualFold(n.MAC, s.Guest) {
				if _, err := os.Stat("/sys/class/net/" + v.tap(i)); err == nil {
					return v.tap(i), nil
				}
			}
		}
		return "", errors.New("the VM runs without this adapter")
	}
	return "", errors.New("the VM is off")
}
