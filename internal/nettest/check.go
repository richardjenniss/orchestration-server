package nettest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// program runs a tool and gets what it says, also when it fails.
func program(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if errors.Is(err, exec.ErrNotFound) {
		return "", fmt.Errorf("this client has no %s. Restart it to load the current version", name)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return string(out), err
}

// link is what ethtool knows of an adapter.
type link struct {
	fields map[string]string
	modes  map[string][]string
}

func readLink(s string) link {
	l := link{map[string]string{}, map[string][]string{}}
	key := ""
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok && !strings.Contains(k, "base") {
			key = k
			l.fields[k] = strings.TrimSpace(v)
		} else {
			v = line
		}
		if strings.Contains(key, "link modes") {
			l.modes[key] = append(l.modes[key], strings.Fields(v)...)
		}
	}
	return l
}

// best is the fastest of some link modes, such as 1000baseT/Full.
func (l link) best(key string) (mb int) {
	for _, m := range l.modes[key] {
		if n, _, ok := strings.Cut(m, "base"); ok {
			v, _ := strconv.Atoi(n)
			mb = max(mb, v)
		}
	}
	return mb
}

var (
	pairOK    = regexp.MustCompile(`Pair ([A-D]) code (.+)`)
	pairFault = regexp.MustCompile(`Pair ([A-D]), fault length: ([0-9.]+)m`)
)

// Link checks the cable of an adapter.
func Link(ctx context.Context, t *proto.StartNetTest, report func(step string, percent float64, r *proto.NetResult)) (*proto.NetResult, error) {
	r := &proto.NetResult{Kind: t.Kind, State: proto.JobPassed}
	e := &engine{r: r, report: report, step: "Reading the link", plan: 10}
	nic, err := ByMAC(t.NIC)
	if err != nil {
		return r, err
	}
	tell(e, 5)
	before := counters(nic)
	problem := func(s string) {
		r.State = proto.JobFailed
		if r.Text != "" {
			r.Text += " "
		}
		r.Text += s
	}
	out, _ := program(ctx, "ethtool", nic)
	l := readLink(out)
	mine, other := l.best("Supported link modes"), l.best("Link partner advertised link modes")
	up := sysfs(nic, "carrier") == "1"
	r.LinkMb = speed(nic)
	r.Facts = [][2]string{{"Adapter", nic}, {"Link", map[bool]string{true: "connected", false: "not connected"}[up]}}
	fact := func(k, v string) {
		if v != "" && !strings.HasPrefix(v, "Unknown") && v != "0" && v != "0 Mbit/s" {
			r.Facts = append(r.Facts, [2]string{k, v})
		}
	}
	fact("Speed", Mb(float64(r.LinkMb)))
	fact("Duplex", strings.ToLower(l.fields["Duplex"]))
	fact("Fastest of the adapter", Mb(float64(mine)))
	fact("Fastest of the other end", Mb(float64(other)))
	if pause, err := program(ctx, "ethtool", "-a", nic); err == nil {
		p := readLink(pause)
		if p.fields["RX"] == "on" || p.fields["TX"] == "on" {
			fact("Flow control", "on. An end can ask the other one to wait, so that speed gets lost instead of frames")
		} else {
			fact("Flow control", "off")
		}
	}
	// The adapter measures the cable itself. Few can.
	e.step = "Measuring the cable"
	tell(e, 20)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	out, err = program(cctx, "ethtool", "--cable-test", nic)
	cancel()
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	rows := e.table("Pairs of the cable", "", 1, "Pair", "State", "Distance to the fault")
	far := map[string]string{}
	for _, m := range pairFault.FindAllStringSubmatch(out, -1) {
		far[m[1]] = m[2] + " m"
	}
	found := false
	for _, m := range pairOK.FindAllStringSubmatch(out, -1) {
		found = true
		ok := strings.TrimSpace(m[2]) == "OK"
		if rows(verdict(ok), m[1], strings.TrimSpace(m[2]), far[m[1]]); !ok {
			problem(fmt.Sprintf("Pair %s of the cable: %s.", m[1], strings.ToLower(strings.TrimSpace(m[2]))))
		}
	}
	if !found {
		r.Tables = nil
		r.Notes = append(r.Notes, "This adapter can't measure its cable. The check uses the speed and the error counters.")
	} else {
		for end := time.Now().Add(15 * time.Second); sysfs(nic, "carrier") != "1" && up && time.Now().Before(end) && ctx.Err() == nil; {
			time.Sleep(200 * time.Millisecond) // the link comes back
		}
	}
	e.step = "Counting errors"
	tell(e, 60)
	select {
	case <-ctx.Done():
		return r, ctx.Err()
	case <-time.After(3 * time.Second):
	}
	now := counters(nic)
	d := now.minus(before)
	x := e.table("Errors", "", 1, "Kind", "Since the start of this PC", "During this check")
	x(verdict(d.CRC == 0), "Damaged frames", frames(now.CRC), frames(d.CRC))
	x("", "No room in the adapter", frames(now.Missed), frames(d.Missed))
	x("", "All errors", frames(now.Errors), frames(d.Errors))
	switch {
	case !up:
		problem("No cable is connected, or the other end is off.")
	case l.fields["Duplex"] == "Half":
		problem("The link is half duplex: one end is set to a fixed speed, or the other end is a hub.")
	}
	if up && mine > 0 && other > 0 && r.LinkMb > 0 && r.LinkMb < min(mine, other) {
		problem(fmt.Sprintf("The link runs at %s, although both ends can do %s. Most often a pair of the cable is broken. Try another cable.", Mb(float64(r.LinkMb)), Mb(float64(min(mine, other)))))
	}
	if d.CRC > 0 || now.CRC > 100 {
		problem("Damaged frames came in. Try another cable or another port of the switch.")
	}
	if r.State == proto.JobPassed {
		r.Text = "The cable looks good."
		if r.LinkMb > 0 {
			r.Text = fmt.Sprintf("The link runs at %s without errors.", Mb(float64(r.LinkMb)))
		}
	}
	return r, nil
}

// targetRE keeps options and other surprises out of the command lines.
var targetRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// Path finds the way to an address and the largest packet that gets there in one piece.
func Path(ctx context.Context, t *proto.StartNetTest, report func(step string, percent float64, r *proto.NetResult)) (*proto.NetResult, error) {
	r := &proto.NetResult{Kind: t.Kind}
	e := &engine{r: r, report: report, plan: 10}
	if !targetRE.MatchString(t.Target) {
		return r, errors.New("the target is a name or an IPv4 address")
	}
	a, err := (&net.Resolver{}).LookupNetIP(ctx, "ip4", t.Target)
	if err != nil || len(a) == 0 {
		return r, fmt.Errorf("the name %s is unknown to the DNS", t.Target)
	}
	ip := a[0].Unmap().String()
	r.Facts = [][2]string{{"Target", t.Target}, {"Address", ip}}
	ping := func(size int, count string) (float64, bool) {
		out, err := program(ctx, "ping", "-n", "-q", "-M", "do", "-c", count, "-i", "0.2", "-W", "1", "-s", fmt.Sprint(size-28), ip)
		// rtt min/avg/max/mdev = 0.1/0.2/0.3/0.0 ms
		if _, s, ok := strings.Cut(out, "min/avg/max/mdev = "); ok {
			v, _ := strconv.ParseFloat(strings.Split(s, "/")[1], 64)
			return v, err == nil
		}
		return -1, false
	}
	e.step = "Calling " + t.Target
	tell(e, 5)
	avg, ok := ping(84, "5")
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	if ok || avg >= 0 {
		r.Facts = append(r.Facts, [2]string{"Delay", ms(avg)})
		e.step = "Looking for the largest packet"
		lo, hi := 84, 9000 // the headers included
		for _, n := range []int{1500, 9000} {
			tell(e, 15)
			if _, ok := ping(n, "2"); ok {
				lo = n
			} else {
				hi = n - 1
				break
			}
		}
		for lo < hi && ctx.Err() == nil {
			n := (lo + hi + 1) / 2
			if _, ok := ping(n, "2"); ok {
				lo = n
			} else {
				hi = n - 1
			}
		}
		what := ""
		switch {
		case lo == 1500:
			what = ", the usual size"
		case lo > 1500:
			what = ", jumbo frames work"
		default:
			what = ", less than the usual 1500. A tunnel or a VPN is on the way, or a wrong setting"
		}
		r.Facts = append(r.Facts, [2]string{"Largest packet", fmt.Sprintf("%d bytes%s", lo, what)})
	} else {
		avg = -1
		r.Notes = append(r.Notes, "The target does not answer a ping. That alone is no fault, firewalls often drop it.")
	}
	e.step = "Following the way"
	tell(e, 50)
	every := "0.5"
	if os.Geteuid() != 0 {
		every = "1" // mtr lets only root ask more often
	}
	out, err := program(ctx, "mtr", "--json", "-c", "10", "-i", every, "-b", ip)
	if err != nil {
		if out != "" {
			err = errors.New(strings.TrimSpace(out))
		}
		return r, err
	}
	hops, err := readMTR(out)
	if err != nil {
		return r, err
	}
	row := e.table("The way", "Delay there and back to each router. One that loses or is slow, while the ones behind it are not, only takes its time to answer.", 2, "Hop", "Router", "Lost", "Average", "Best", "Worst")
	for _, h := range hops {
		row("", append([]string{strconv.Itoa(h.Count)}, h.cells()...)...)
	}
	last := len(hops) - 1
	arrived := last >= 0 && strings.Contains(hops[last].Host, ip) && hops[last].Loss < 100
	if arrived && avg < 0 {
		avg = hops[last].Avg
	}
	steps := "1 step"
	if len(hops) != 1 {
		steps = fmt.Sprintf("%d steps", len(hops))
	}
	switch {
	case !arrived && avg < 0:
		r.State, r.Text = proto.JobFailed, fmt.Sprintf("%s does not answer.", t.Target)
	case arrived && hops[last].Loss > 0:
		r.State, r.Text = proto.JobFailed, fmt.Sprintf("%s answers after %s, but %s of the packets were lost.", t.Target, ms(hops[last].Avg), percent(hops[last].Loss))
	default:
		r.State, r.Text = proto.JobPassed, fmt.Sprintf("%s answers after %s, %s away.", t.Target, ms(max(avg, 0)), steps)
	}
	return r, nil
}

type hop struct {
	Count int     `json:"count"`
	Host  string  `json:"host"`
	Loss  float64 `json:"Loss%"`
	Avg   float64 `json:"Avg"`
	Best  float64 `json:"Best"`
	Worst float64 `json:"Wrst"`
}

func (h hop) cells() []string {
	if h.Host == "???" {
		return []string{"does not answer", "", "", "", ""}
	}
	return []string{h.Host, percent(h.Loss), ms(h.Avg), ms(h.Best), ms(h.Worst)}
}

func readMTR(s string) ([]hop, error) {
	var x struct {
		Report struct {
			Hubs []json.RawMessage `json:"hubs"`
		} `json:"report"`
	}
	if err := json.Unmarshal([]byte(s), &x); err != nil {
		return nil, fmt.Errorf("mtr: %s", strings.TrimSpace(s[:min(len(s), 200)]))
	}
	var l []hop
	for _, b := range x.Report.Hubs {
		var h hop
		if err := json.Unmarshal(b, &h); err != nil { // old versions write the number as text
			var o struct {
				Count string `json:"count"`
			}
			json.Unmarshal(b, &o)
			h.Count, _ = strconv.Atoi(o.Count)
		}
		l = append(l, h)
	}
	return l, nil
}
