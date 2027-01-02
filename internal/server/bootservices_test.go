package server

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// addBoot puts one of the boot services beside what serviceServer has.
func addBoot(t *testing.T, s *Server, h *fakeHost, kind, address string) *Service {
	t.Helper()
	v := newService(kind)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, kind, address); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	in, err := s.startRequest(s.store.Get(), s.store.Get().service(v.ID))
	if err != nil {
		t.Fatal(err)
	}
	h.Start(context.Background(), in)
	return s.store.Get().service(v.ID)
}

func TestBootServicesMove(t *testing.T) {
	s, h, _ := serviceServer(t)
	dns := addBoot(t, s, h, svcDNS, "10.77.0.21")
	tftp := addBoot(t, s, h, svcTFTP, "10.77.0.22")
	dhcp := addBoot(t, s, h, svcDHCP, "10.77.0.23")
	if b := h.on[tftp.ID].Binds; len(b) != 1 || b[0].From != s.cfg.TFTPDir || b[0].To != "srv/tftp" || b[0].Write {
		t.Errorf("the boot files are not in the container: %+v", b)
	}
	if len(h.on[dns.ID].Binds) != 0 {
		t.Error("the DNS server sees folders of this server")
	}
	h.ran("")
	st := s.store.Get()
	for _, k := range bootKinds {
		s.tend(st, k)
		if s.boot.moves.address(k) != st.serviceOf(k).Address {
			t.Fatalf("%s did not move: %s", k, s.boot.why(k))
		}
	}
	all := strings.Join(h.scripts, "\n")
	for _, want := range []string{"listen-on { 127.0.0.1; 10.77.0.21; }", `"next-server": "10.77.0.22"`, `"10.77.0.21, 10.77.0.1"`, `"interfaces": [`} {
		if !strings.Contains(all, want) {
			t.Errorf("the settings in the containers lack %s", want)
		}
	}
	// The built-in DHCP server gets the same settings, for the case that it has to take over.
	if err := s.sys.Apply(st); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(s.sys.path("/etc/kea/kea-dhcp4.conf")); !strings.Contains(string(b), `"next-server": "10.77.0.22"`) {
		t.Error("the built-in DHCP server does not know the TFTP server")
	}
	h.ran("")
	for _, k := range bootKinds {
		s.tend(st, k)
	}
	if len(h.scripts) > 0 {
		t.Errorf("nothing changed, and still something ran in the containers: %s", h.scripts[0])
	}

	// A new server process finds out what had moved.
	if b := newBootState(&System{Root: s.cfg.Root, Dev: true}); b.moves.address(svcDNS) != "10.77.0.21" {
		t.Error("after a restart this server would start its own DNS server beside the container")
	}

	// The container ends.
	h.Stop(context.Background(), tftp.ID, true)
	s.tend(st, svcTFTP)
	if s.boot.moves.address(svcTFTP) != "" || s.sys.tftpAddress(st) != "10.77.0.1" {
		t.Error("clients are still sent to a TFTP server that is off")
	}
	// Deleted.
	s.store.Update(func(st *State) error {
		st.Services = slices.DeleteFunc(st.Services, func(v *Service) bool { return v.Kind == svcDHCP })
		return nil
	})
	s.tend(s.store.Get(), svcDHCP)
	if s.boot.moves.address(svcDHCP) != "" {
		t.Error("the deleted DHCP server still counts")
	}
	_ = dhcp
}

func TestBootServicesComeBack(t *testing.T) {
	s, h, _ := serviceServer(t)
	v := addBoot(t, s, h, svcDNS, "10.77.0.21")
	h.fail = "named-checkconf"
	s.tend(s.store.Get(), svcDNS)
	if s.boot.moves.address(svcDNS) != "" || s.boot.why(svcDNS) == "" {
		t.Fatal("it moved although its settings failed")
	}
	if n := s.bootNotices(s.store.Get()); len(n) != 1 || !strings.Contains(n[0].Text, "not in its container") {
		t.Errorf("the Summary does not tell it: %v", n)
	}
	h.fail = ""
	s.tend(s.store.Get(), svcDNS)
	if s.boot.moves.address(svcDNS) != "" {
		t.Error("it tries again at once")
	}
	s.boot.again[svcDNS] = retry{tries: 1}
	s.tend(s.store.Get(), svcDNS)
	if s.boot.moves.address(svcDNS) == "" {
		t.Fatal("it does not try again")
	}
	if s.boot.again[svcDNS].tries != 1 {
		t.Error("a container that fails again and again would be tried without a longer wait")
	}
	if err := s.stopService(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	if s.boot.moves.address(svcDNS) != "" {
		t.Error("nobody does the work after a stop")
	}
}

func TestBootServicesSmall(t *testing.T) {
	s, _, _ := serviceServer(t)
	st := s.store.Get()
	for _, k := range bootKinds {
		v := newService(k)
		if err := v.checkSize(); err != nil {
			t.Errorf("%s: %v", k, err)
		}
		if w := st.wanted(v); w["wazuh"] != "" {
			t.Errorf("%s gets the Wazuh agent", k)
		}
		if _, ok := st.wanted(v)["ldap"]; ok || v.closed() == "" {
			t.Errorf("%s has accounts", k)
		}
		if v.rank() == 0 {
			t.Errorf("%s does not start first", k)
		}
	}
	v := newService(svcMQTT)
	if v.MemoryMB = 256; v.checkSize() == nil {
		t.Error("other services are allowed too little memory")
	}
}

func TestLeaseFile(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	got := leaseFile([]keaLease{
		{Address: "10.77.0.100", MAC: "52:54:00:00:00:01", Hostname: "pc-1.orch.lan", Given: now.Unix(), Valid: 3600, Subnet: 1, Client: "01:52"},
		{Address: "10.77.0.101", MAC: "52:54:00:00:00:02", Hostname: "a,b\n", Given: now.Unix(), Valid: 60, Subnet: 1, State: keaDeclined},
	})
	want := leaseHead + "10.77.0.100,52:54:00:00:00:01,01:52,3600,1800003600,1,0,0,pc-1.orch.lan,0,,0\n10.77.0.101,52:54:00:00:00:02,,60,1800000060,1,0,0,,1,,0\n"
	if got != want {
		t.Errorf("got\n%s", got)
	}
	y := &System{Root: t.TempDir(), Dev: true}
	p := y.path(keaLeases)
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p+".2", []byte("old"), 0o644)
	if err := y.writeLeases(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p + ".2"); err == nil {
		t.Error("old leases are left, and Kea would read them")
	}
}

func TestRelays(t *testing.T) {
	r := &relays{}
	// A DNS server that answers with the question, in capital letters for the second one.
	silent, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer silent.Close()
	good, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer good.Close()
	go func() {
		b := make([]byte, 600)
		for {
			n, from, err := good.ReadFrom(b)
			if err != nil {
				return
			}
			good.WriteTo(append(b[:n:n], "answer"...), from)
		}
	}()
	free := func() string {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	at, allowed := free(), true
	r.put("lookup", "x", func() (*relay, error) {
		return r.openDNS(at, []string{silent.LocalAddr().String(), good.LocalAddr().String()}, func(a string) bool { return allowed && a == "127.0.0.1" })
	})
	defer r.stop()
	ask := func(wait time.Duration) string {
		c, err := net.Dial("udp4", at)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.Write([]byte("0123456789ab"))
		c.SetDeadline(time.Now().Add(wait))
		b := make([]byte, 600)
		n, _ := c.Read(b)
		return string(b[:n])
	}
	if a := ask(8 * time.Second); a != "0123456789abanswer" {
		t.Errorf("got %q from the second server", a)
	}
	allowed = false
	if a := ask(300 * time.Millisecond); a != "" {
		t.Error("a machine that may not ask gets an answer")
	}

	r.own = map[string]bool{"10.77.0.1": true}
	r.note(svcDNS, "10.77.0.1")
	r.note(svcDNS, "10.77.0.60")
	if m := r.seen(svcDNS); len(m) != 1 || m["10.77.0.60"].IsZero() {
		t.Errorf("seen %v", m)
	}
}

// A TFTP server answers from another port for each file.
func TestRelayTFTP(t *testing.T) {
	r := &relays{}
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	go func() {
		b := make([]byte, 600)
		for {
			_, from, err := u.ReadFrom(b)
			if err != nil {
				return
			}
			go func() {
				c, _ := net.ListenPacket("udp4", "127.0.0.1:0")
				defer c.Close()
				c.WriteTo([]byte("\x00\x03\x00\x01first"), from)
				p := make([]byte, 600)
				c.SetDeadline(time.Now().Add(3 * time.Second))
				if n, _, err := c.ReadFrom(p); err == nil && string(p[:n]) == "\x00\x04\x00\x01" {
					c.WriteTo([]byte("\x00\x03\x00\x02second"), from)
				}
			}()
		}
	}()
	x, err := r.openTFTP("127.0.0.1:0", u.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer x.close[0].Close()
	at := x.close[0].(net.PacketConn).LocalAddr()
	c, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.WriteTo([]byte("\x00\x01boot.ipxe\x00octet\x00"), at)
	b := make([]byte, 600)
	n, from, err := c.ReadFrom(b)
	if err != nil || string(b[4:n]) != "first" {
		t.Fatalf("%q %v", b[:n], err)
	}
	c.WriteTo([]byte("\x00\x04\x00\x01"), from)
	if n, _, err = c.ReadFrom(b); err != nil || string(b[4:n]) != "second" {
		t.Fatalf("%q %v", b[:n], err)
	}
}

func TestBootServicePage(t *testing.T) {
	s, h, _ := serviceServer(t)
	addBoot(t, s, h, svcDNS, "10.77.0.21")
	s.tend(s.store.Get(), svcDNS)
	s.boot.relays.note(svcDNS, "10.77.0.1") // tendRelays knows it as this server's own
	s.tendRelays(s.store.Get())
	s.boot.relays.note(svcDNS, "10.77.0.60")
	var out servicesView
	if c := caller(t, s)("GET", "/api/services", nil, &out); c != http.StatusOK {
		t.Fatal(c)
	}
	for _, v := range out.Services {
		if v.Kind == svcGLPI && v.Boot != nil {
			t.Error("GLPI has a built-in twin")
		}
		if v.Kind == svcDNS && (v.Boot == nil || !v.Boot.Inside || len(v.Boot.Old) == 0) {
			t.Errorf("%+v", v.Boot)
		}
	}
}
