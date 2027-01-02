package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// System applies configuration to the operating system. In development mode
// it only writes files under Root and runs nothing.
type System struct {
	Root string // "" on the appliance
	Dev  bool

	ctx context.Context // of the task that its commands belong to

	moves *bootMoves // DHCP, DNS and TFTP that work in containers now
}

// with lets the commands that follow belong to the task of ctx.
func (y *System) with(ctx context.Context) *System {
	x := *y
	x.ctx = ctx
	return &x
}

func (y *System) path(p string) string { return filepath.Join(y.Root, p) }

func (y *System) run(name string, args ...string) (string, error) {
	if y.Dev {
		return "", nil
	}
	ctx := context.Background()
	if y.ctx != nil {
		ctx = values(ctx, y.ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := trace.Command(ctx, name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// put writes a file when its content differs and reports whether it did.
func (y *System) put(p, body string, mode os.FileMode) (bool, error) {
	p = y.path(p)
	if old, err := os.ReadFile(p); err == nil && string(old) == body {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	return true, writeAtomic(p, []byte(body), mode)
}

// Apply brings network, DHCP and DNS in line with the state. Services are
// only touched when their configuration changed.
func (y *System) Apply(s *State) error {
	if s.AdminHash == "" || s.Settings.Interface == "" {
		return nil // first boot: stay silent on the network until setup is done
	}
	if err := y.applyNetwork(s.Settings); err != nil {
		return err
	}
	if err := y.applyKea(s); err != nil {
		return err
	}
	if err := y.applyBIND(s); err != nil {
		return err
	}
	return y.applyTime(s)
}

func (y *System) applyNetwork(c Settings) error {
	match, dev, port := fmt.Sprintf("MACAddress=%s\nType=ether", c.Interface), "", ""
	if c.Bridge {
		// The bridge has the same address and type, but a kind, unlike a real adapter.
		port = fmt.Sprintf("[Match]\n%s\nKind=!*\n\n[Link]\nRequiredForOnline=no\n\n[Network]\nBridge=%s\nLinkLocalAddressing=no\n", match, agent.HostBridge)
		// The same MAC address as before, so that nothing changes for others. The
		// adapters of containers may come and go without the bridge losing it.
		dev = fmt.Sprintf("[NetDev]\nName=%s\nKind=bridge\nMACAddress=%s\n\n[Bridge]\nSTP=no\nForwardDelaySec=0\n", agent.HostBridge, c.Interface)
		match = "Name=" + agent.HostBridge
	}
	lan := fmt.Sprintf(`[Match]
%s

[Link]
RequiredForOnline=no

[Network]
Address=%s
LinkLocalAddressing=no
IPv6AcceptRA=no
ConfigureWithoutCarrier=yes
IgnoreCarrierLoss=yes
`, match, c.Address)
	if c.Router != "" {
		// A direct uplink wins over the router when both exist.
		lan += fmt.Sprintf("\n[Route]\nGateway=%s\nMetric=2048\n", c.Router)
	}
	lan += c.routes()
	up := ""
	if u := c.Uplink; u.Interface != "" {
		up = fmt.Sprintf("[Match]\nMACAddress=%s\nType=ether\n\n[Link]\nRequiredForOnline=no\n\n[Network]\n", u.Interface)
		if u.Mode == "dhcp" {
			up += "DHCP=ipv4\n"
		} else {
			up += "Address=" + u.Address + "\n"
			if u.Gateway != "" {
				up += "Gateway=" + u.Gateway + "\n"
			}
		}
	}
	dns := "[Resolve]\nLLMNR=no\nMulticastDNS=no\n"
	if f := forwarders(c); len(f) > 0 {
		dns += "DNS=" + strings.Join(f, " ") + "\n"
	}
	ch1, err := y.put("/etc/systemd/network/10-orch-clients.network", lan, 0o644)
	if err != nil {
		return err
	}
	ch2, err := y.put("/etc/systemd/network/20-orch-uplink.network", up, 0o644)
	if err != nil {
		return err
	}
	ch3, err := y.put("/etc/systemd/resolved.conf.d/orch.conf", dns, 0o644)
	if err != nil {
		return err
	}
	if ch3 {
		if _, err := y.run("systemctl", "restart", "systemd-resolved"); err != nil {
			return err
		}
	}
	ch4, err := y.put("/etc/systemd/network/10-orch-bridge.netdev", dev, 0o644)
	if err != nil {
		return err
	}
	ch5, err := y.put("/etc/systemd/network/05-orch-bridge-port.network", port, 0o644)
	if err != nil {
		return err
	}
	if ch1 || ch2 || ch4 || ch5 {
		// A restart also drops addresses that are no longer configured.
		if _, err := y.run("systemctl", "restart", "systemd-networkd"); err != nil {
			return err
		}
		y.waitForAddress(c.IP())
	}
	return nil
}

func (y *System) waitForAddress(ip string) {
	for i := 0; i < 40 && !y.Dev; i++ {
		if out, _ := y.run("ip", "-4", "-o", "addr", "show"); strings.Contains(out, " "+ip+"/") {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func forwarders(c Settings) []string {
	if len(c.UpstreamDNS) > 0 {
		return c.UpstreamDNS
	}
	if c.Router != "" {
		return []string{c.Router}
	}
	return nil
}

type m = map[string]any

// nameServers are ours, without the one in a container. See State.nameServers.
func (c *Settings) nameServers() []string {
	l := []string{c.IP()}
	if c.DNS2 != "" {
		l = append(l, c.DNS2)
	}
	return l
}

func keaConfig(s *State, ifname string) ([]byte, error) {
	return keaConfigFor(s, ifname, s.Settings.IP())
}

// keaConfigFor has the address of the TFTP server, which may be in a container.
func keaConfigFor(s *State, ifname, tftp string) ([]byte, error) {
	c := s.Settings
	if _, err := netip.ParsePrefix(c.Address); err != nil {
		return nil, err
	}
	subnets := []m{}
	for _, l := range c.lans() {
		opts := []m{
			{"name": "domain-name-servers", "data": strings.Join(s.nameServers(), ", ")},
			{"name": "domain-name", "data": c.Domain},
			{"name": "ntp-servers", "data": c.IP()},
		}
		if l.router != "" {
			opts = append(opts, m{"name": "routers", "data": l.router})
		}
		n := m{
			"id": 1, "subnet": l.prefix.String(),
			"pools":        []m{{"pool": l.start.String() + " - " + l.end.String()}},
			"next-server":  tftp,
			"option-data":  opts,
			"reservations": s.keaReservations(&l),
		}
		if l.sub != nil {
			n["id"] = l.sub.ID
			if l.sub.Relay != "" { // otherwise Kea knows the network by the relay's address in it
				n["relay"] = m{"ip-addresses": []string{l.sub.Relay}}
			}
		}
		subnets = append(subnets, n)
	}
	conf := m{
		"interfaces-config": m{
			"interfaces":                      []string{ifname},
			"service-sockets-max-retries":     100000,
			"service-sockets-retry-wait-time": 3000,
		},
		"authoritative":                true,
		"match-client-id":              false, // iPXE and Linux send different ids; the MAC is stable
		"valid-lifetime":               c.LeaseSeconds,
		"lease-database":               m{"type": "memfile", "persist": true, "name": "/var/lib/kea/kea-leases4.csv", "lfc-interval": 3600},
		"host-reservation-identifiers": []string{"hw-address"},
		"control-socket":               m{"socket-type": "unix", "socket-name": keaSocket},
		"hooks-libraries":              []m{{"library": keaLeaseCmds}},
		"subnet4":                      subnets,
		"client-classes":               netbootClasses(s, tftp),
		"loggers":                      []m{{"name": "kea-dhcp4", "severity": "WARN", "output_options": []m{{"output": "stdout"}}}},
	}
	return json.MarshalIndent(m{"Dhcp4": conf}, "", "  ")
}

// keaReservations are the machines that get something of their own in a network.
func (s *State) keaReservations(l *lan) []m {
	c := &s.Settings
	// Kea wants one entry for each machine. A reservation that no longer fits the network is left out.
	res, seen, kept := []m{}, map[string]bool{}, map[string]m{}
	keep := func(mac, address string) {
		if a, err := netip.ParseAddr(address); err == nil && l.prefix.Contains(a) && c.canReserve(address) == nil && kept[mac] == nil {
			kept[mac] = m{"hw-address": mac, "ip-address": address}
			res = append(res, kept[mac])
		}
	}
	for _, cl := range s.Clients { // first, because the client uses it in any case
		if a, _, ok := strings.Cut(staticAddress(cl), "/"); ok && macRE.MatchString(cl.BootMAC) {
			keep(cl.BootMAC, a)
		}
	}
	for _, r := range s.Reservations {
		keep(r.MAC, r.Address)
	}
	// Per-client DNS applies to the client itself and to its VM's adapters.
	for _, cl := range s.Clients {
		var o []m
		if len(cl.DNS.Servers) > 0 {
			o = append(o, m{"name": "domain-name-servers", "data": strings.Join(cl.DNS.Servers, ", ")})
		}
		if cl.DNS.Search != "" {
			o = append(o, m{"name": "domain-name", "data": cl.DNS.Search})
		}
		if len(o) == 0 {
			continue
		}
		macs := append([]string{}, cl.MACs...)
		for _, n := range cl.vmNICs() {
			macs = append(macs, n.MAC)
		}
		for _, mac := range macs {
			if macRE.MatchString(mac) && !seen[mac] {
				seen[mac] = true
				if k := kept[mac]; k != nil {
					k["option-data"] = o
					continue
				}
				res = append(res, m{"hw-address": mac, "option-data": o})
			}
		}
	}
	return res
}

// netbootClasses give iPXE to machines that boot from the network by
// themselves. Their second request comes from that iPXE, which names itself
// (image/ipxe/embed.ipxe) and needs no file any more. Some network adapters and
// virtual machines have an iPXE of their own, and those do need ours. VMs on the clients are left out: a VM without
// a system would otherwise become a client too.
func netbootClasses(s *State, tftp string) []m {
	var vms []string
	for _, c := range s.Clients {
		for _, n := range c.vmNICs() {
			if macRE.MatchString(n.MAC) {
				vms = append(vms, "pkt4.mac == 0x"+strings.ReplaceAll(n.MAC, ":", ""))
			}
		}
	}
	var out []m
	not := "not (option[77].text == 'orchestration')"
	if len(vms) > 0 {
		out = append(out, m{"name": "vm", "test": strings.Join(vms, " or ")})
		not += " and not member('vm')"
	}
	pxe := "substring(option[60].text,0,9) == 'PXEClient' and " + not + " and "
	return append(out,
		m{"name": "netboot-bios", "test": pxe + "option[93].hex == 0x0000", "next-server": tftp, "boot-file-name": "ipxe/undionly.kpxe"},
		// 7 and 9 both mean 64-bit UEFI, depending on the age of the firmware.
		m{"name": "netboot-uefi", "test": pxe + "(option[93].hex == 0x0007 or option[93].hex == 0x0009)", "next-server": tftp, "boot-file-name": "ipxe/snponly.efi"})
}

func (y *System) applyKea(s *State) error {
	ifname := "eth0"
	if !y.Dev {
		var err error
		if ifname, err = s.Settings.iface(); err != nil {
			return err
		}
	}
	if y.moves != nil {
		y.moves.mu.Lock()
		defer y.moves.mu.Unlock()
	}
	b, err := keaConfigFor(s, ifname, y.tftpAddress(s))
	if err != nil {
		return err
	}
	changed, err := y.put("/etc/kea/kea-dhcp4.conf", string(b), 0o644)
	if err != nil || !changed {
		return err
	}
	if _, err := y.run("kea-dhcp4", "-t", y.path("/etc/kea/kea-dhcp4.conf")); err != nil {
		return err
	}
	if y.moves.address(svcDHCP) != "" {
		return nil // it reads this when it has to take over
	}
	_, err = y.run("systemctl", "restart", "kea-dhcp4-server")
	return err
}

func dnsNames(s *State) map[string]string {
	out := map[string]string{}
	ip, err := netip.ParsePrefix(s.Settings.Address)
	if err != nil {
		return out
	}
	for _, c := range s.Clients {
		if a, err := netip.ParseAddr(c.LastIP); err == nil && s.Settings.lanOf(c.LastIP) != nil && nameRE.MatchString(c.Name) {
			out[c.Name] = a.String()
		}
	}
	if name, _, a := s.glpiRecord(); name != "" {
		out[name] = a
	}
	for _, v := range s.Services {
		if a, err := netip.ParseAddr(v.Address); err == nil && ip.Contains(a) {
			out[v.Host] = a.String()
		}
	}
	out["server"] = ip.Addr().String()
	return out
}

func bindFiles(s *State) (options, local, fwd, rev, glpi string) {
	return bindFilesFor(s, s.Settings.IP())
}

// bindFilesFor is for the DNS server with this address, which may be in a container.
func bindFilesFor(s *State, address string) (options, local, fwd, rev, glpi string) {
	c := s.Settings
	p, _ := netip.ParsePrefix(c.Address)
	var b strings.Builder
	fmt.Fprintf(&b, "options {\n\tdirectory \"/var/cache/bind\";\n\tlisten-on { 127.0.0.1; %s; };\n\tlisten-on-v6 { none; };\n", address)
	fmt.Fprintf(&b, "\tallow-query { localhost; %s; };\n\tallow-transfer { none; };\n\tdnssec-validation no;\n", strings.Join(c.networks(), "; "))
	f := forwarders(c)
	if len(f) > 0 && address != c.IP() && c.Uplink.Interface != "" {
		f = []string{c.IP() + " port " + lookupPort} // the container has no other way to the second adapter
	}
	if len(f) > 0 {
		fmt.Fprintf(&b, "\trecursion yes;\n\tforward only;\n\tforwarders { %s; };\n", strings.Join(f, "; "))
	} else if len(s.Domains) > 0 {
		// Only these domains can be looked up. Nothing listens on that port, so that
		// questions about other names fail at once.
		b.WriteString("\trecursion yes;\n\tforward only;\n\tforwarders { 127.0.0.1 port 1; };\n")
	} else {
		b.WriteString("\trecursion no;\n")
	}
	b.WriteString("};\n")

	o := p.Addr().As4()
	revZone := fmt.Sprintf("%d.%d.%d.in-addr.arpa", o[2], o[1], o[0])
	local = fmt.Sprintf("zone \"%s\" { type primary; file \"/var/lib/bind/orch.zone\"; };\nzone \"%s\" { type primary; file \"/var/lib/bind/orch.rev\"; };\n", c.Domain, revZone)
	local += forwardZones(s.Domains)
	_, glpiZone, glpiAddress := s.glpiRecord()
	if glpiZone != "" {
		local += fmt.Sprintf("zone \"%s\" { type primary; file \"/var/lib/bind/orch.glpi\"; };\n", glpiZone)
	}

	names := dnsNames(s)
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// The serial is filled in when the content changes.
	head := fmt.Sprintf("$TTL 60\n@ IN SOA server.%s. admin.%s. ( SERIAL 3600 600 604800 60 )\n@ IN NS server.%s.\n", c.Domain, c.Domain, c.Domain)
	fwd, rev = head, head
	for _, k := range keys {
		fwd += fmt.Sprintf("%s IN A %s\n", k, names[k])
		a := netip.MustParseAddr(names[k]).As4()
		if a[0] == o[0] && a[1] == o[1] && a[2] == o[2] {
			rev += fmt.Sprintf("%d IN PTR %s.%s.\n", a[3], k, c.Domain)
		}
	}
	if glpiZone != "" { // a zone for this one name, so that the rest of its domain is still asked elsewhere
		glpi = head + "@ IN A " + glpiAddress + "\n"
	}
	return b.String(), local, fwd, rev, glpi
}

func (y *System) applyBIND(s *State) error {
	if y.moves != nil {
		y.moves.mu.Lock()
		defer y.moves.mu.Unlock()
	}
	options, local, fwd, rev, glpi := bindFiles(s)
	zones := map[string]string{"/var/lib/bind/orch.zone": fwd, "/var/lib/bind/orch.rev": rev}
	if glpi != "" {
		zones["/var/lib/bind/orch.glpi"] = glpi
	}
	conf, err := y.put("/etc/bind/named.conf.options", options, 0o644)
	if err != nil {
		return err
	}
	c2, err := y.put("/etc/bind/named.conf.local", local, 0o644)
	if err != nil {
		return err
	}
	changed := false
	serial := fmt.Sprint(uint32(time.Now().Unix()))
	for name, body := range zones {
		ch, err := y.put(name+".src", body, 0o644)
		if err != nil {
			return err
		}
		if ch {
			changed = true
			if _, err := y.put(name, strings.Replace(body, "SERIAL", serial, 1), 0o644); err != nil {
				return err
			}
		}
	}
	if conf || c2 {
		if _, err := y.run("named-checkconf", "-z"); err != nil {
			return err
		}
	}
	if y.moves.address(svcDNS) != "" {
		return nil // it reads this when it has to take over
	}
	if conf || c2 {
		_, err = y.run("systemctl", "restart", "named")
	} else if changed {
		_, err = y.run("rndc", "reload")
	}
	return err
}

// iface is the network device with the address on the client network.
func (c *Settings) iface() (string, error) {
	name, err := ifaceByMAC(c.Interface)
	if err == nil && c.Bridge {
		name = agent.HostBridge
	}
	return name, err
}

func ifaceByMAC(mac string) (string, error) {
	for _, n := range serverNICs() {
		if n.MAC == mac {
			return n.Name, nil
		}
	}
	return "", fmt.Errorf("the client network adapter %s is not in this machine. Choose another on the server console", mac)
}

// serverNICs lists the machine's physical wired adapters.
func serverNICs() []proto.NIC {
	out := []proto.NIC{}
	ents, _ := os.ReadDir("/sys/class/net")
	for _, e := range ents {
		d := filepath.Join("/sys/class/net", e.Name())
		if _, err := os.Stat(d + "/device"); err != nil {
			continue
		}
		if _, err := os.Stat(d + "/wireless"); err == nil {
			continue
		}
		n := proto.NIC{Name: e.Name(), MAC: sysfs(d + "/address"), Carrier: sysfs(d+"/carrier") == "1"}
		fmt.Sscan(sysfs(d+"/speed"), &n.SpeedMb)
		if l, err := os.Readlink(d + "/device/driver"); err == nil {
			n.Driver = filepath.Base(l)
		}
		out = append(out, n)
	}
	return out
}

func sysfs(p string) string {
	b, _ := os.ReadFile(p)
	return string(bytes.TrimSpace(b))
}
