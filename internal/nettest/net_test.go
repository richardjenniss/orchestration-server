package nettest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/rawnet"
)

func TestMain(m *testing.M) {
	// Each end runs in a network of its own, as a program of its own.
	if b := os.Getenv("NETTEST_RUN"); b != "" {
		var t proto.StartNetTest
		var err error
		if err = json.Unmarshal([]byte(b), &t); err == nil {
			if err = t.Check(); err == nil {
				var r *proto.NetResult
				r, err = Run(context.Background(), &t, func(step string, p float64, r *proto.NetResult) {
					if os.Getenv("NETTEST_SHOW") != "" {
						fmt.Fprintf(os.Stderr, "%5.1f %% %s\n", p, step)
					}
				})
				json.NewEncoder(os.Stdout).Encode(r)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if nic := os.Getenv("NETTEST_ANSWER"); nic != "" {
		if err := Answer(context.Background(), nic, bytes.Repeat([]byte{7}, 32), 0); err != nil {
			fmt.Fprintln(os.Stderr, "far end:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if mac := os.Getenv("NETTEST_LOOP"); mac != "" {
		r, err := Loop(context.Background(), &proto.StartNetTest{Kind: proto.NetLoop, NIC: mac, Seconds: 4}, func(string, float64, *proto.NetResult) {})
		fmt.Println(text(r), err)
		os.Exit(0)
	}
	if mac := os.Getenv("NETTEST_TESTER"); mac != "" {
		tester(mac)
		os.Exit(0)
	}
	if b := os.Getenv("NETTEST_LIMIT"); b != "" {
		limiter(b)
	}
	os.Exit(m.Run())
}

// limiter passes frames on from p0 to p1 and back. The first way has a speed limit
// in Mbit/s on the wire, for one VLAN or 0 for all.
func limiter(s string) {
	var mb float64
	var vlan int
	fmt.Sscan(s, &mb, &vlan)
	for i := range 2 {
		in, _ := net.InterfaceByName(fmt.Sprint("p", i))
		out, _ := net.InterfaceByName(fmt.Sprint("p", 1-i))
		r, err := rawnet.Open(in.Index, 0, []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 1 << 18}}, false)
		if err != nil {
			panic(err)
		}
		o, err := rawnet.NewSender(out.Index)
		if err != nil {
			panic(err)
		}
		room, last := 0.0, int64(0)
		go r.Run(&sync.Mutex{}, func() bool { return false }, func(b []byte, x rawnet.Info) {
			at, tag := x.At, x.Tag
			if i == 0 && b[offHead+5] <= kindProbe && (vlan == 0 || int(tag&0xfff) == vlan) {
				room = min(room+float64(at-last)*mb/8000, 20000)
				last = at
				if n := float64(len(b) + fcsLen + wireGap); room < n {
					return
				} else {
					room -= n
				}
			}
			if tag != 0 {
				b = append(append(append([]byte{}, b[:12]...), 0x81, 0, byte(tag>>8), byte(tag)), b[12:]...)
			}
			o.One(b)
		})
	}
	select {}
}

var nth atomic.Int32

func sh(t *testing.T, line string) {
	t.Helper()
	if out, err := exec.Command("sh", "-c", line).CombinedOutput(); err != nil {
		t.Skipf("no network namespaces here: %s: %v %s", line, err, out)
	}
}

// cable connects two namespaces.
func cable(t *testing.T) (ns, macs [2]string) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("needs iproute2")
	}
	n := fmt.Sprint(os.Getpid()%10000, "x", nth.Add(1))
	n = strings.ReplaceAll(n, " ", "")
	ns = [2]string{"nta" + n, "ntb" + n}
	for i, x := range ns {
		sh(t, "ip netns add "+x)
		t.Cleanup(func() { exec.Command("ip", "netns", "del", x).Run() })
		macs[i] = fmt.Sprintf("02:00:00:00:77:0%d", i+1)
	}
	sh(t, fmt.Sprintf("ip -n %s link add e0 address %s type veth peer name e0 address %s netns %s", ns[0], macs[0], macs[1], ns[1]))
	for _, x := range ns {
		sh(t, "ip -n "+x+" link set e0 up")
	}
	return ns, macs
}

// bridged connects two namespaces through a third with a bridge, where rules for
// the frames that come from the first one can do harm.
func bridged(t *testing.T, rules string) (ns, macs [2]string) {
	ns, macs = cable(t)
	m := "ntm" + strings.TrimPrefix(ns[0], "nta")
	sh(t, "ip netns add "+m)
	t.Cleanup(func() { exec.Command("ip", "netns", "del", m).Run() })
	sh(t, "ip -n "+m+" link add name br0 type bridge && ip -n "+m+" link set br0 up")
	for i, x := range ns {
		if i == 0 {
			sh(t, "ip -n "+x+" link del e0")
		}
		sh(t, fmt.Sprintf("ip -n %s link add e0 address %s type veth peer name p%d netns %s && ip -n %s link set e0 up && ip -n %s link set p%d master br0 up", x, macs[i], i, m, x, m, i))
	}
	if limit, ok := strings.CutPrefix(rules, "limit "); ok {
		sh(t, "ip -n "+m+" link set br0 down")
		c := exec.Command("ip", "netns", "exec", m, os.Args[0])
		c.Env, c.Stderr = append(os.Environ(), "NETTEST_LIMIT="+limit), os.Stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return ns, macs
	}
	sh(t, "ip netns exec "+m+" nft '"+`table netdev x { chain in { type filter hook ingress device "p0" priority 0; `+rules+" }; }'")
	return ns, macs
}

func run(t *testing.T, rules string, x proto.StartNetTest) *proto.NetResult {
	t.Helper()
	ns, macs := [2]string{}, [2]string{}
	if rules == "" {
		ns, macs = cable(t)
	} else {
		ns, macs = bridged(t, rules)
	}
	x.ID, x.NIC, x.PeerMAC, x.Name, x.Peer, x.Key = "1", macs[0], macs[1], "A", "B", bytes.Repeat([]byte{7}, 32)
	b, _ := json.Marshal(x)
	far := exec.Command("ip", "netns", "exec", ns[1], os.Args[0])
	far.Env, far.Stderr = append(os.Environ(), "NETTEST_ANSWER=e0"), os.Stderr
	if err := far.Start(); err != nil {
		t.Fatal(err)
	}
	near := exec.Command("ip", "netns", "exec", ns[0], os.Args[0])
	near.Env, near.Stderr = append(os.Environ(), "NETTEST_RUN="+string(b)), os.Stderr
	out, err := near.Output()
	if err != nil {
		t.Errorf("the test: %v", err)
	}
	ended := make(chan error, 1)
	go func() { ended <- far.Wait() }()
	select {
	case err := <-ended:
		if err != nil {
			t.Error("far end:", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the far end goes on")
		far.Process.Kill()
	}
	var r proto.NetResult
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Log(text(&r))
	return &r
}

func text(r *proto.NetResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n%v\n", r.State, r.Text, r.Facts)
	for _, x := range r.Tables {
		fmt.Fprintf(&b, "== %s\n%s\n", x.Title, strings.Join(x.Head, " | "))
		for _, y := range x.Rows {
			fmt.Fprintf(&b, "%s  [%s]\n", strings.Join(y.Cells, " | "), y.State)
		}
	}
	fmt.Fprintln(&b, strings.Join(r.Notes, "\n"))
	fmt.Fprintln(&b, len(r.Live), "points")
	return b.String()
}

func TestBERT(t *testing.T) {
	r := run(t, "", proto.StartNetTest{Kind: proto.NetBERT, LimitMb: 200, Seconds: 5, Way: proto.WayBoth, VLAN: 7})
	if r.State != proto.JobPassed {
		t.Error("errors on a perfect cable")
	}
}

func TestQuick(t *testing.T) {
	r := run(t, "", proto.StartNetTest{Kind: proto.NetQuick, LimitMb: 300})
	if r.State != proto.JobPassed || len(r.Live) < 10 {
		t.Error("a perfect cable failed")
	}
}

func TestErrors(t *testing.T) {
	// 1 of 1000 frames is lost and 1 of 1000 has other bytes.
	r := run(t, "udp dport 49184-49198 numgen inc mod 1000 0 drop; udp dport 49184-49198 numgen inc mod 1000 0 @th,800,16 set 0xffff;",
		proto.StartNetTest{Kind: proto.NetBERT, LimitMb: 100, Seconds: 5, Pattern: 15})
	a, b := r.Tables[0].Rows[0], r.Tables[0].Rows[1]
	if r.State != proto.JobFailed || a.State != proto.JobFailed || b.State != proto.JobPassed {
		t.Error("the errors were not noticed, or in the wrong direction")
	}
	if !strings.HasPrefix(a.Cells[4], "41 (0.1") || a.Cells[2] == "0" || b.Cells[2] != "0" {
		t.Error("wrong numbers", a.Cells)
	}
}

func TestRFC2544(t *testing.T) {
	r := run(t, "limit 110 0", proto.StartNetTest{Kind: proto.NetRFC, LimitMb: 200, Seconds: 1, Sizes: []int{256, 1518}, Parts: []string{proto.PartThroughput, proto.PartBurst}})
	for _, x := range r.Tables[0].Rows[:2] {
		var mb float64
		if fmt.Sscan(x.Cells[2], &mb); mb < 107 || mb > 110.5 {
			t.Errorf("%v, want 110", x.Cells)
		}
	}
	for _, x := range r.Tables[0].Rows[2:] {
		if x.Cells[3] != "100.0 %" {
			t.Error("the way back has no limit", x.Cells)
		}
	}
}

func TestY1564(t *testing.T) {
	s := []proto.NetService{{Name: "Voice", CIR: 2, Size: 128, VLAN: 10, Priority: 5, MaxLoss: .01, MaxDelay: 5, MaxVar: 2},
		{Name: "Data", CIR: 40, EIR: 20, Size: 1024, VLAN: 20, MaxLoss: .01, MaxDelay: 5, MaxVar: 2, Police: true}}
	r := run(t, "limit 62 20",
		proto.StartNetTest{Kind: proto.NetY1564, LimitMb: 200, Seconds: 1, Perform: 3, Services: s, Way: proto.WayOut})
	if r.State != proto.JobPassed || len(r.Tables) != 3 {
		t.Error("not passed")
	}
	s[1].CIR = 70
	r = run(t, "limit 62 20",
		proto.StartNetTest{Kind: proto.NetY1564, LimitMb: 200, Seconds: 1, Services: s[1:], Way: proto.WayOut})
	if r.State != proto.JobFailed || !strings.Contains(r.Text, "Data, A to B, 100 %") {
		t.Error("the limit of the network was not noticed")
	}
}

// tester sends 1000 frames in VLAN 5 to a port of its own and 10 to the DNS, and
// says how many come back with everything in its place.
func tester(far string) {
	i, _ := net.InterfaceByName("e0")
	r, err := rawnet.Open(i.Index, 0, udpFilter, false)
	if err != nil {
		panic(err)
	}
	o, _ := rawnet.NewSender(i.Index)
	good, all := 0, 0
	stop := atomic.Bool{}
	done := make(chan bool)
	go func() {
		r.Run(&sync.Mutex{}, stop.Load, func(b []byte, x rawnet.Info) {
			tag := x.Tag
			all++
			u := b[ethLen+ipLen:]
			if net.HardwareAddr(b[:6]).String() == i.HardwareAddr.String() && net.HardwareAddr(b[6:12]).String() == far && tag == 3<<13|5 &&
				string(b[ethLen+12:ethLen+20]) == "\x0a\x00\x00\x02\x0a\x00\x00\x01" && u[0] == 0x1f && u[1] == 0x91 && u[2] == 0x1f && u[3] == 0x90 {
				good++
			}
		})
		close(done)
	}()
	a := addr{ip: [4]byte{10, 0, 0, 1}}
	copy(a.mac[:], i.HardwareAddr)
	z := addr{ip: [4]byte{10, 0, 0, 2}, vlan: 5, prio: 3}
	z.mac, _ = macOf(far)
	f, _ := build(512, &a, &z, 8080, 8081)
	dns, _ := build(512, &a, &z, 8080, 53)
	for range 1000 {
		o.One(f)
		time.Sleep(50 * time.Microsecond)
	}
	for range 10 {
		o.One(dns)
	}
	time.Sleep(300 * time.Millisecond)
	stop.Store(true)
	<-done
	fmt.Print(good, all)
}

func TestLoop(t *testing.T) {
	ns, macs := cable(t)
	far := exec.Command("ip", "netns", "exec", ns[1], os.Args[0])
	far.Env = append(os.Environ(), "NETTEST_LOOP="+macs[1])
	var b bytes.Buffer
	far.Stdout, far.Stderr = &b, &b
	if err := far.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	c := exec.Command("ip", "netns", "exec", ns[0], os.Args[0])
	c.Env = append(os.Environ(), "NETTEST_TESTER="+macs[1])
	out, err := c.CombinedOutput()
	far.Wait()
	t.Log(b.String())
	if err != nil || string(out) != "1000 1000" {
		t.Errorf("%s %v", out, err)
	}
	if !strings.Contains(b.String(), "1,000") {
		t.Error("wrong count")
	}
}

func TestPath(t *testing.T) {
	if _, err := exec.LookPath("mtr"); err != nil {
		t.Skip("needs mtr")
	}
	r, err := Path(t.Context(), &proto.StartNetTest{Kind: proto.NetPath, Target: "localhost"}, func(string, float64, *proto.NetResult) {})
	t.Log(text(r), err)
	if err != nil || r.State != proto.JobPassed || r.Tables[0].Rows[0].Cells[1] != "localhost (127.0.0.1)" {
		t.Error(err)
	}
	if _, err := Path(t.Context(), &proto.StartNetTest{Target: "-h"}, nil); err == nil {
		t.Error("an option counts as a target")
	}
}

func TestReadLink(t *testing.T) {
	l := readLink(`Settings for eth0:
	Supported link modes:   10baseT/Half 10baseT/Full
	                        1000baseT/Full
	Supported pause frame use: Symmetric
	Advertised link modes:  10baseT/Half
	Link partner advertised link modes:  10baseT/Half 100baseT/Full
	                                     2500baseT/Full
	Link partner advertised pause frame use: Symmetric
	Speed: 100Mb/s
	Duplex: Half
`)
	if l.best("Supported link modes") != 1000 || l.best("Link partner advertised link modes") != 2500 || l.fields["Duplex"] != "Half" {
		t.Errorf("%+v", l)
	}
}

func TestDelays(t *testing.T) {
	var d delays
	for i := range 1000 {
		d.add(int64(i+1) * 1000)
	}
	r := d.take()
	if r.Min != .001 || r.Max != 1 || r.P99 < .95 || r.P99 > 1 || r.N != 1000 {
		t.Errorf("%+v", r)
	}
	for _, v := range []int64{0, 100, 6300, 6400, 6500, 1e6, 1e9, 1e11} {
		if x := slotValue(slot(v)); x > v || float64(v-x) > float64(v)*.04 {
			t.Errorf("%d becomes %d", v, x)
		}
	}
}
