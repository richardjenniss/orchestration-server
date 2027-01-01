package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// bootBridge joins the adapter the client booted from and any virtual
// adapter that shares it.
const bootBridge = "br0"

var macRE = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)

// NetSetup writes the network configuration before systemd-networkd starts.
func NetSetup(b Boot, dir string) error {
	if !macRE.MatchString(b.MAC) {
		return fmt.Errorf("the boot file gave no valid adapter address (%q)", b.MAC)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files := map[string]string{
		"10-br0.netdev":  "[NetDev]\nName=" + bootBridge + "\nKind=bridge\nMACAddress=" + b.MAC + "\n\n[Bridge]\nSTP=no\nForwardDelaySec=0\n",
		"10-br0.network": "[Match]\nName=" + bootBridge + "\n\n[Network]\nDHCP=ipv4\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n\n[DHCPv4]\nClientIdentifier=mac\nUseDomains=yes\n",
		"20-boot.network": "[Match]\nMACAddress=" + b.MAC + "\nType=ether\nKind=!*\n\n[Network]\nBridge=" + bootBridge +
			"\nLinkLocalAddressing=no\n",
	}
	for n, body := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func setDNS(ctx context.Context, d proto.DNS) error {
	if len(d.Servers) == 0 && d.Search == "" {
		// Back to what DHCP says.
		if err := run(ctx, "resolvectl", "revert", bootBridge); err != nil {
			return err
		}
		return run(ctx, "networkctl", "renew", bootBridge)
	}
	if len(d.Servers) > 0 {
		if err := run(ctx, "resolvectl", append([]string{"dns", bootBridge}, d.Servers...)...); err != nil {
			return err
		}
	}
	if d.Search != "" {
		return run(ctx, "resolvectl", "domain", bootBridge, d.Search)
	}
	return nil
}

func physicalByMAC(mac string) (string, error) {
	for _, n := range physicalNICs() {
		if strings.EqualFold(n.MAC, mac) {
			return n.Name, nil
		}
	}
	return "", fmt.Errorf("network adapter %s is not in this client any more", mac)
}

// bridgeFor returns the bridge of a physical adapter and creates it if needed.
func bridgeFor(ctx context.Context, adapter, bootMAC string) (string, error) {
	if strings.EqualFold(adapter, bootMAC) {
		if _, err := os.Stat("/sys/class/net/" + bootBridge); err != nil {
			return "", errors.New("the shared network bridge is missing")
		}
		return bootBridge, nil
	}
	nic, err := physicalByMAC(adapter)
	if err != nil {
		return "", err
	}
	br := "vb" + strings.ReplaceAll(adapter, ":", "")
	br = br[:14]
	if _, err := os.Stat("/sys/class/net/" + br); err != nil {
		if err := run(ctx, "ip", "link", "add", "name", br, "type", "bridge", "stp_state", "0", "forward_delay", "0"); err != nil {
			return "", err
		}
	}
	// The hypervisor itself stays off this network.
	os.WriteFile("/proc/sys/net/ipv6/conf/"+br+"/disable_ipv6", []byte("1"), 0o644)
	os.WriteFile("/proc/sys/net/ipv6/conf/"+nic+"/disable_ipv6", []byte("1"), 0o644)
	for _, args := range [][]string{{"link", "set", nic, "master", br, "up"}, {"link", "set", br, "up"}} {
		if err := run(ctx, "ip", args...); err != nil {
			return "", err
		}
	}
	return br, nil
}

func addTap(ctx context.Context, t, bridge string) error {
	run(ctx, "ip", "link", "del", t)
	if err := run(ctx, "ip", "tuntap", "add", "dev", t, "mode", "tap"); err != nil {
		return err
	}
	os.WriteFile("/proc/sys/net/ipv6/conf/"+t+"/disable_ipv6", []byte("1"), 0o644)
	return run(ctx, "ip", "link", "set", t, "master", bridge, "up")
}

// connectNet makes the tap devices of the VM's network adapters.
func (v *vmManager) connectNet(ctx context.Context, nics []proto.VMNIC) error {
	bridging.Lock()
	defer bridging.Unlock()
	for i, n := range nics {
		br, err := bridgeFor(ctx, n.Adapter, v.bootMAC)
		if err != nil {
			return err
		}
		if err := addTap(ctx, v.tap(i), br); err != nil {
			return err
		}
	}
	return nil
}

// cleanNet removes the VM's tap devices, and the bridges that nobody uses any more.
func (v *vmManager) cleanNet(ctx context.Context) {
	bridging.Lock()
	defer bridging.Unlock()
	ents, _ := os.ReadDir("/sys/class/net")
	prefix := strings.TrimSuffix(v.tap(0), "0")
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			run(ctx, "ip", "link", "del", e.Name())
		}
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "vb") && !bridgeUsed(e.Name()) {
			run(ctx, "ip", "link", "del", e.Name())
		}
	}
}

// bridging makes sure that a bridge doesn't go away while another VM is about to use it.
var bridging sync.Mutex

// bridgeUsed tells whether a VM or a container is connected to a bridge. The
// client's own adapter is always there.
func bridgeUsed(br string) bool {
	l, _ := os.ReadDir("/sys/class/net/" + br + "/brif")
	for _, e := range l {
		if _, err := os.Stat("/sys/class/net/" + e.Name() + "/device"); err != nil {
			return true
		}
	}
	return false
}
