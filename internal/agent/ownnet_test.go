package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStaticFromBootFile(t *testing.T) {
	b := ParseCmdline("orch.mac=aa:bb:cc:00:00:01 orch.server=10.77.0.1 orch.ip=10.80.0.20/24 orch.gw=10.80.0.1")
	d := t.TempDir()
	if err := NetSetup(b, d); err != nil {
		t.Fatal(err)
	}
	c, _ := os.ReadFile(filepath.Join(d, addressFile))
	for _, w := range []string{"Address=10.80.0.20/24\n", "Gateway=10.80.0.1\n", "DNS=10.77.0.1\n"} {
		if !strings.Contains(string(c), w) {
			t.Errorf("%s lacks %s", c, w)
		}
	}
	if strings.Contains(string(c), "DHCP") {
		t.Error(string(c))
	}
	b = ParseCmdline("orch.mac=aa:bb:cc:00:00:01 orch.ip=garbage")
	if err := NetSetup(b, d); err != nil {
		t.Fatal(err)
	}
	if c, _ := os.ReadFile(filepath.Join(d, addressFile)); !strings.Contains(string(c), "DHCP=ipv4") {
		t.Errorf("a damaged address must lead to DHCP: %s", c)
	}
}

func TestParseLease(t *testing.T) {
	at := time.Unix(1000, 0)
	l := parseLease("# This is private data. Do not parse.\nADDRESS=10.80.0.100\nNETMASK=255.255.255.0\nROUTER=10.80.0.1\nSERVER_ADDRESS=10.77.0.1\nNEXT_SERVER=10.77.0.1\nLIFETIME=12h\nDNS=10.77.0.1 9.9.9.9\nDOMAINNAME=orch.lan\n", at)
	if l == nil || l.Server != "10.77.0.1" || l.Router != "10.80.0.1" || len(l.DNS) != 2 || l.Expires.Sub(at) != 12*time.Hour || l.Renew.Sub(at) != 6*time.Hour {
		t.Errorf("%+v", l)
	}
	if timeSpan("1d 2h 3min 4s") != 26*time.Hour+184*time.Second || timeSpan("43200") != 12*time.Hour || timeSpan("infinity") != 0 {
		t.Error("time spans")
	}
	if parseLease("", at) != nil {
		t.Error("a lease out of nothing")
	}
	route := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\nbr0\t00000000\t0100500A\t0003\t0\t0\t1024\t00000000\n"
	if g := gatewayOf(route, "br0"); g != "10.80.0.1" {
		t.Error(g)
	}
}
