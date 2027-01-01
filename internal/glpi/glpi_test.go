package glpi

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func open(t *testing.T, g *glpitest.GLPI) *Client {
	t.Helper()
	ts := httptest.NewServer(g)
	t.Cleanup(ts.Close)
	c, err := Open(context.Background(), Login{Address: ts.URL, User: "orch", Password: "secret", AllowHTTP: true, Entity: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestSignIn(t *testing.T) {
	ctx, g := context.Background(), &glpitest.GLPI{AppToken: "app"}
	plain, enc := httptest.NewServer(g), httptest.NewTLSServer(g)
	defer plain.Close()
	defer enc.Close()
	good := Login{Address: enc.URL, User: "orch", Password: "secret", AppToken: "app", Entity: 4}
	try := func(f func(*Login)) error {
		l := good
		f(&l)
		c, err := Open(ctx, l)
		if err == nil {
			c.Close()
		}
		return err
	}
	var ce *CertError
	var pe *PlainError
	if err := try(func(*Login) {}); !errors.As(err, &ce) {
		t.Fatalf("a self-signed certificate: %v", err)
	}
	if err := try(func(l *Login) { l.Address = plain.URL }); !errors.As(err, &pe) {
		t.Errorf("without encryption: %v", err)
	}
	if g.Logins != 0 {
		t.Error("the password was sent before anyone agreed")
	}
	pin := ce.Fingerprint
	if err := try(func(l *Login) { l.Fingerprint = pin }); err != nil {
		t.Errorf("accepted certificate: %v", err)
	}
	if err := try(func(l *Login) { l.Fingerprint = strings.Repeat("0", 64) }); !errors.As(err, &ce) {
		t.Errorf("another certificate: %v", err)
	}
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: enc.Certificate().Raw}))
	if err := try(func(l *Login) { l.CACert = ca }); err != nil {
		t.Errorf("own CA: %v", err)
	}
	for want, f := range map[string]func(*Login){
		"user name or password": func(l *Login) { l.Password = "wrong" }, "application token": func(l *Login) { l.AppToken = "" }, "entity": func(l *Login) { l.Entity = 9 }} {
		if err := try(func(l *Login) { l.Fingerprint = pin; f(l) }); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

func TestRedirectToAnotherServer(t *testing.T) {
	g := &glpitest.GLPI{}
	other := httptest.NewServer(g)
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+r.URL.Path, http.StatusFound)
	}))
	defer first.Close()
	if _, err := Open(context.Background(), Login{Address: first.URL, User: "orch", Password: "secret", AllowHTTP: true, Entity: -1}); err == nil || g.Logins != 0 {
		t.Errorf("the password went to another server: %v", err)
	}
}

func machine() *Computer {
	return &Computer{Name: "PC1", DrivesRead: true, Key: "K", Hardware: proto.Hardware{Manufacturer: "Dell Inc.", Model: "OptiPlex", Serial: "S & 1", UUID: "u-1", Chassis: "Notebook",
		CPUs:   []proto.HWProcessor{{Name: "i5", Cores: 4, Threads: 8}},
		Memory: []proto.HWMemory{{MiB: 8192, Type: "DDR4", Slot: "A1", Serial: "m1"}, {MiB: 8192, Type: "DDR4", Slot: "A2", Serial: "m2"}},
		Disks:  []proto.HWDisk{{Name: "sda", Model: "SSD", Serial: "d1", MiB: 1000}}, Ports: []proto.HWPort{{Name: "eth0", MAC: "aa:bb:cc:00:00:01", IPs: []string{"10.0.0.5"}}}},
		Volumes: []proto.WinVolume{{Path: "/dev/sda3", FSType: "BitLocker", MiB: 900, Role: "Windows"}},
		Windows: &proto.Windows{Volume: "/dev/sda3", Product: "Microsoft Windows 11 Pro", Release: "24H2", Software: []proto.Software{{Name: "7-Zip", Version: "24"}, {Name: "Zoom", Version: "6"}}}}
}

func TestComputerTwice(t *testing.T) {
	ctx, g := context.Background(), &glpitest.GLPI{}
	c := open(t, g)
	m := machine()
	if x, err := c.FindComputer(ctx, &m.Hardware); x != nil || err != nil {
		t.Fatal(x, err)
	}
	send := func(m *Computer, old int, prune bool) *Report {
		t.Helper()
		rep := &Report{}
		if _, err := c.SendComputer(ctx, m, old, prune, rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if r := send(m, 0, false); len(r.Problems) > 0 {
		t.Errorf("%q", r.Problems)
	}
	n := g.Count()
	x, err := c.FindComputer(ctx, &m.Hardware)
	if err != nil || x == nil || x.By != "serial number" {
		t.Fatal(x, err)
	}
	if r := send(m, x.ID, false); len(r.Problems) > 0 || g.Count() != n {
		t.Errorf("an update added %d entries, %q", g.Count()-n, r.Problems)
	}
	if d := g.Rows("Item_Disk"); len(d) != 1 || d[0]["mountpoint"] != "C:" || d[0]["encryption_tool"] != "BitLocker" {
		t.Errorf("%v", d)
	}

	// One module and one program are gone.
	m.Hardware.Memory, m.Windows.Software = m.Hardware.Memory[:1], m.Windows.Software[:1]
	if r := send(m, x.ID, false); len(r.Problems) != 1 || len(g.Rows("Item_DeviceMemory")) != 2 {
		t.Errorf("%q", r.Problems)
	}
	if r := send(m, x.ID, true); len(r.Problems) != 0 || len(g.Rows("Item_DeviceMemory")) != 1 || len(g.Rows("Item_SoftwareVersion")) != 1 {
		t.Errorf("%q", r.Problems)
	}

	// A running VM hides the drives, which must not look like removed volumes.
	m.DrivesRead, m.Volumes, m.Windows = false, nil, nil
	if send(m, x.ID, true); len(g.Rows("Item_Disk")) != 1 || len(g.Rows("Item_OperatingSystem")) != 1 {
		t.Error("removed what was only not read")
	}
}

func TestRefusedPart(t *testing.T) {
	g := &glpitest.GLPI{Refuse: "Item_DeviceHardDrive"}
	c, rep := open(t, g), &Report{}
	if _, err := c.SendComputer(context.Background(), machine(), 0, false, rep); err != nil || len(rep.Problems) != 1 || len(g.Rows("Item_OperatingSystem")) != 1 {
		t.Errorf("%v %q", err, rep.Problems)
	}
}

func TestDeviceTwice(t *testing.T) {
	ctx, g := context.Background(), &glpitest.GLPI{}
	c := open(t, g)
	d := &netscan.Device{Address: "10.0.0.2", Name: "sw1", Manufacturer: "Cisco", Model: "SG350", Serial: "X1", VLANs: map[int]string{1: "default", 20: "Office"}, VLANsComplete: true, Ports: []*netscan.Port{
		{Index: 1, Role: netscan.Ethernet, Name: "gi1", MAC: "aa:00:00:00:00:01", Mbit: 1000, Admin: 1, Oper: 1, Socket: "RJ45", VLANs: map[int]bool{1: false, 20: true}},
		{Index: 2, Role: netscan.Ethernet, Name: "gi2", MAC: "aa:00:00:00:00:02", Mbit: 1000, Admin: 1, Oper: 2, Socket: "SFP", VLANs: map[int]bool{20: false}}}}
	var n int
	for i := range 2 {
		x, err := c.FindDevice(ctx, d)
		if err != nil || (x == nil) != (i == 0) {
			t.Fatal(i, x, err)
		}
		old := 0
		if x != nil {
			old = x.ID
		}
		rep := &Report{}
		if _, err := c.SendDevice(ctx, d, "Switch", old, rep); err != nil || len(rep.Problems) > 0 {
			t.Fatal(err, rep.Problems)
		}
		if i == 0 {
			n = g.Count()
		}
	}
	if g.Count() != n || len(g.Rows("NetworkPort_Vlan")) != 3 || len(g.Rows(socketType)) != 2 {
		t.Errorf("%d entries, then %d; %d VLANs, %d sockets", n, g.Count(), len(g.Rows("NetworkPort_Vlan")), len(g.Rows(socketType)))
	}
}

func TestPanel(t *testing.T) {
	ctx, g := context.Background(), &glpitest.GLPI{}
	c := open(t, g)
	p := &Panel{Units: 1, Ports: 24, Kind: "RJ45 keystone"}
	if _, err := c.SendPanel(ctx, p, &Report{}); err != nil {
		t.Fatal(err)
	}
	if l := g.Rows(socketType); len(l) != 48 || l[0]["name"] != "Port 01 front" || l[1]["name"] != "Port 01 rear" {
		t.Errorf("%d sockets", len(l))
	}
	if _, err := c.SendPanel(ctx, p, &Report{}); err == nil {
		t.Error("the same template was added twice")
	}
	for _, p := range []Panel{{Units: 0, Ports: 24, Kind: "RJ45 keystone"}, {Units: 1, Ports: 0, Kind: "RJ45 keystone"}, {Units: 1, Ports: 24, Kind: "SC"}} {
		if p.Validate() == nil {
			t.Errorf("%+v accepted", p)
		}
	}
}

func vm(running bool) *Computer {
	m := &Computer{Name: "web", DrivesRead: true, Windows: &proto.Windows{Linux: true, Product: "Debian GNU/Linux", Release: "13", Build: "6.12", Software: []proto.Software{{Name: "bash", Version: "5"}}},
		Hardware: proto.Hardware{UUID: "vm-1", Virtual: true, Chassis: "Virtual machine", Disks: []proto.HWDisk{{Name: "disk0", Slot: "disk0", Model: "QEMU HARDDISK", MiB: 10}, {Name: "disk1", Slot: "disk1", Model: "QEMU HARDDISK", MiB: 20}},
			Ports: []proto.HWPort{{Name: "net0", MAC: "52:54:00:00:00:01"}}},
		Guest: &Guest{UUID: "vm-1", Name: "web", Kind: "QEMU", Running: running, VCPU: 2, MiB: 2048}, Host: &machine().Hardware}
	if running {
		m.Hardware.Ports[0].IPs = []string{"10.0.0.9"}
	}
	return m
}

// A VM is a computer of its own and is in the list of the one that it is on.
func TestVirtualMachine(t *testing.T) {
	for _, old := range []bool{false, true} {
		g, kind, owner := &glpitest.GLPI{}, "ItemVirtualMachine", "items_id"
		if old {
			g.Unknown, kind, owner = kind, "ComputerVirtualMachine", "computers_id"
		}
		ctx, c := context.Background(), open(t, g)
		send := func(m *Computer) *Report {
			t.Helper()
			rep, was := &Report{}, 0
			x, err := c.FindComputer(ctx, &m.Hardware)
			if x != nil {
				was = x.ID
			}
			if err == nil {
				_, err = c.SendComputer(ctx, m, was, false, rep)
			}
			if err != nil {
				t.Fatal(err)
			}
			return rep
		}
		id := func(h *proto.Hardware) int { x, _ := c.FindComputer(ctx, h); return x.ID }

		// Alone, the VM has nothing to be connected with.
		if r := send(vm(false)); len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "not in GLPI") || len(g.Rows(kind)) != 0 {
			t.Errorf("%q %v", r.Problems, g.Rows(kind))
		}
		// The client connects those that GLPI has.
		pc := machine()
		pc.Guests = []Guest{*vm(false).Guest, {UUID: "never-sent", Name: "other"}}
		if r := send(pc); len(r.Problems) != 0 {
			t.Errorf("%q", r.Problems)
		}
		l := g.Rows(kind)
		if len(l) != 1 || int(l[0][owner].(float64)) != id(&pc.Hardware) || l[0]["uuid"] != "vm-1" || l[0]["ram"] != 2048.0 {
			t.Fatalf("%v", l)
		}
		// Later it runs, has a new name and an address.
		m := vm(true)
		m.Guest.Name = "web2"
		n := g.Count()
		if r := send(m); len(r.Problems) != 0 {
			t.Errorf("%q", r.Problems)
		}
		if l = g.Rows(kind); len(l) != 1 || l[0]["name"] != "web2" || len(g.Rows("NetworkPort")) != 2 || len(g.Rows("Item_DeviceHardDrive")) != 3 {
			t.Errorf("%v", l)
		}
		if a := g.Count() - n; a != 2 { // NetworkName, VirtualMachineState "running"
			t.Errorf("an update added %d entries", a)
		}
		if k := g.Rows("OperatingSystemKernel"); len(k) != 2 || k[0]["name"] != "Linux" {
			t.Errorf("%v", k)
		}
		// It moves to another client.
		other := machine()
		other.Hardware.Serial, other.Hardware.UUID = "S2", "u-2"
		send(other)
		m.Host = &other.Hardware
		if r := send(m); len(r.Problems) != 0 {
			t.Errorf("%q", r.Problems)
		}
		if l = g.Rows(kind); len(l) != 1 || int(l[0][owner].(float64)) != id(&other.Hardware) {
			t.Errorf("%v", l)
		}
	}
}
