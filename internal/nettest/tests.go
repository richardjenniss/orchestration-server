package nettest

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// table adds a table to the result and returns how to add a row to it.
func (e *engine) table(title, text string, keys int, head ...string) func(state string, cells ...string) {
	e.r.Tables = append(e.r.Tables, proto.NetTable{Title: title, Text: text, Head: head, Keys: keys, Rows: []proto.NetRow{}})
	i := len(e.r.Tables) - 1
	return func(state string, cells ...string) {
		e.r.Tables[i].Rows = append(e.r.Tables[i].Rows, proto.NetRow{Cells: cells, State: state})
		tell(e, e.percent(0))
	}
}

func (e *engine) flow(size int, mb float64) Flow {
	return Flow{Size: size, Rate: perSecond(mb, size), VLAN: e.t.VLAN, Prio: e.t.Priority}
}

func verdict(ok bool) string {
	if ok {
		return proto.JobPassed
	}
	return proto.JobFailed
}

const sec = time.Second

// ---- the quick test: 20 seconds ----

func (e *engine) quick() error {
	groups := e.ways()
	each := 5 * sec
	both := e.t.Way == proto.WayEach
	if !both {
		each = 15 * sec
	}
	e.plan = 2 + float64(len(groups))*each.Seconds()
	if both {
		e.plan += 5
	}
	row := e.table("Result", "", 1, "Direction", "Speed", "Of the link", "Lost", "Delay", "Delay under load", "Variation")
	// The delay of an idle network first.
	e.step = "Measuring the delay"
	idle := Flow{Size: 128, Rate: 100, Probe: 5, VLAN: e.t.VLAN, Prio: e.t.Priority}
	var quiet []outcome
	e.idle = true
	for _, g := range groups {
		o, err := e.trial(g, []Flow{idle}, 2*sec/time.Duration(len(groups)))
		if err != nil {
			return err
		}
		quiet = append(quiet, o...)
	}
	e.idle = false
	best, worst := math.Inf(1), 0.0
	run := func(g []way, name string, d time.Duration) error {
		f := e.flow(1518, e.link)
		f.Probe = 20
		e.step = "Sending " + name
		o, err := e.trial(g, []Flow{f}, d)
		if err != nil {
			return err
		}
		for i, w := range g {
			x := o[i]
			got := x.sentMb(0) * (1 - x.lossOf(0)/100)
			best, worst = min(best, got), max(worst, x.lossOf(0))
			before := "" // both ways at once: it was measured above
			if len(quiet) > 0 && len(quiet) == len(groups)*len(g) {
				k := i
				if len(groups) == 2 && w.back {
					k = 1
				}
				before = ms(quiet[k].delay[0].Avg)
			}
			title := w.id
			if len(g) > 1 {
				title += ", both at once"
			}
			row("", title, Mb(got), fmt.Sprintf("%.1f %%", got/e.link*100), fmt.Sprintf("%s (%s)", percent(x.lossOf(0)), frames(x.lost(0))), before, ms(x.delay[0].Avg), ms(x.got.Services[0].variation()))
		}
		return nil
	}
	for _, g := range groups {
		name := g[0].name
		if len(g) > 1 {
			name = "both ways at once"
		}
		if err := run(g, name, each); err != nil {
			return err
		}
	}
	if both {
		if err := run([]way{groups[0][0], groups[1][0]}, "both ways at once", 5*sec); err != nil {
			return err
		}
		e.r.Tables[0].Rows[2].Cells[4], e.r.Tables[0].Rows[3].Cells[4] = "", ""
	}
	p := best / e.link * 100
	switch {
	case p >= 97 && worst < .1:
		e.r.State, e.r.Text = proto.JobPassed, fmt.Sprintf("The network carries its full speed of %s.", Mb(e.link))
	case e.slow || e.pcDrops > 0:
		e.r.Text = fmt.Sprintf("At least %s got through. A PC was the limit, not the network.", Mb(best))
	default:
		e.r.State, e.r.Text = proto.JobFailed, fmt.Sprintf("Only %s of %s got through, and up to %s of the frames were lost.", Mb(best), Mb(e.link), percent(worst))
	}
	return nil
}

// ---- RFC 2544 ----

// rated is a speed in percent of the link.
func (e *engine) rated(g []way, size int, pct float64, d time.Duration, probe int) ([]outcome, error) {
	f := e.flow(size, e.link*pct/100)
	f.Probe = probe
	return e.trial(g, []Flow{f}, d)
}

func lossOf(o []outcome) (l float64) {
	for i := range o {
		l = max(l, o[i].loss())
	}
	return l
}

func (e *engine) rfc2544() error {
	t, groups, d := e.t, e.ways(), time.Duration(e.t.Seconds)*sec
	has := func(p string) bool { return slices.Contains(t.Parts, p) }
	n := float64(len(groups) * len(t.Sizes))
	// How many trials a search needs is a guess: seldom more than 6.
	if has(proto.PartThroughput) || has(proto.PartLatency) {
		e.plan += n * 4 * d.Seconds()
	}
	if has(proto.PartLatency) {
		e.plan += n * d.Seconds()
	}
	if has(proto.PartLoss) {
		e.plan += n * 3 * d.Seconds()
	}
	if has(proto.PartBurst) {
		e.plan += n * 6
	}
	e.r.Facts = append(e.r.Facts, [2]string{"Time of each trial", fmt.Sprintf("%d s", t.Seconds)}, [2]string{"Loss that counts as none", percent(t.MaxLoss)})
	name := func(g []way) string {
		if len(g) > 1 {
			return "Both at once"
		}
		return g[0].id
	}
	type key struct{ g, size int }
	through := map[key]float64{}
	full := true
	lowest := 100.0
	if has(proto.PartThroughput) || has(proto.PartLatency) {
		row := e.table("Throughput", "The highest speed at which nothing was lost.", 2, "Direction", "Frame size", "Speed on the wire", "Of the link", "Frame data", "Frames per second")
		for gi, g := range groups {
			for _, size := range t.Sizes {
				e.step = fmt.Sprintf("Throughput, %s, %d bytes", name(g), size)
				lo, hi, pct := 0.0, 100.0, 100.0
				var best []outcome
				for range 12 {
					o, err := e.rated(g, size, pct, d, 0)
					if err != nil {
						return err
					}
					l := lossOf(o)
					if l <= t.MaxLoss {
						lo, best = pct, o
						if o[0].late() || pct >= 100 {
							break // it can't go faster
						}
					} else {
						hi = pct
					}
					if hi-lo <= .5 {
						break
					}
					// What got through is a better guess than the middle.
					pct = (lo + hi) / 2
					if guess := hi * (1 - l/100) * .999; l > t.MaxLoss && guess > pct && guess < hi-.1 {
						pct = guess
					}
				}
				if best == nil {
					full, lowest = false, 0
					row(proto.JobFailed, name(g), fmt.Sprint(size), "none", "0 %", "", "")
					continue
				}
				mb := math.Inf(1)
				for i := range best {
					mb = min(mb, best[i].sentMb(0))
				}
				through[key{gi, size}] = min(mb/e.link*100, 100)
				p := mb / e.link * 100
				lowest = min(lowest, p)
				state := ""
				if p >= 99 {
					state = proto.JobPassed
				} else {
					full = false
				}
				fps := perSecond(mb, size)
				row(state, name(g), fmt.Sprint(size), Mb(mb), fmt.Sprintf("%.1f %%", min(p, 100)), Mb(fps*float64(size)*8/1e6), frames(uint64(fps)))
			}
		}
	}
	if has(proto.PartLatency) {
		row := e.table("Latency", "There and back, at the speed of the throughput test.", 2, "Direction", "Frame size", "Smallest", "Average", "99 % below", "Largest", "Variation one way")
		for gi, g := range groups {
			for _, size := range t.Sizes {
				p := through[key{gi, size}]
				if p == 0 {
					continue
				}
				e.step = fmt.Sprintf("Latency, %s, %d bytes", name(g), size)
				o, err := e.rated(g, size, p, d, 5)
				if err != nil {
					return err
				}
				for i, w := range g {
					x := o[i].delay[0]
					row("", w.id, fmt.Sprint(size), ms(x.Min), ms(x.Avg), ms(x.P99), ms(x.Max), ms(o[i].got.Services[0].variation()))
				}
			}
		}
	}
	if has(proto.PartLoss) {
		head := []string{"Direction", "Frame size"}
		for p := 100; p >= 10; p -= 10 {
			head = append(head, fmt.Sprintf("%d %%", p))
		}
		row := e.table("Frame loss", "Lost frames at each speed, until two speeds in a row lose nothing.", 2, head...)
		for _, g := range groups {
			for _, size := range t.Sizes {
				e.step = fmt.Sprintf("Frame loss, %s, %d bytes", name(g), size)
				cells, none := []string{name(g), fmt.Sprint(size)}, 0
				for p := 100.0; p >= 10; p -= 10 {
					if none == 2 {
						cells = append(cells, "")
						continue
					}
					o, err := e.rated(g, size, p, d, 0)
					if err != nil {
						return err
					}
					l := lossOf(o)
					if l == 0 {
						none++
					} else {
						none = 0
					}
					c := percent(l)
					if o[0].late() {
						c += " *"
					}
					cells = append(cells, c)
				}
				row("", cells...)
			}
		}
		if e.slow {
			e.r.Tables[len(e.r.Tables)-1].Text += " * The PC sent less than this speed."
		}
	}
	if has(proto.PartBurst) {
		row := e.table("Back-to-back", "The longest burst at full speed of which nothing was lost, up to two seconds.", 2, "Direction", "Frame size", "Frames in a burst", "Duration")
		for _, g := range groups {
			for _, size := range t.Sizes {
				e.step = fmt.Sprintf("Back-to-back, %s, %d bytes", name(g), size)
				top := uint64(perSecond(e.link, size) * 2)
				lo, hi, n := uint64(0), top, top
				for range 22 {
					o, err := e.burst(g, size, n)
					if err != nil {
						return err
					}
					if lossOf(o) <= t.MaxLoss {
						lo = n
					} else {
						hi = n
					}
					if lo == top || hi-lo <= max(lo/100, 1) {
						break
					}
					n = (lo + hi) / 2
				}
				state := ""
				if lo == top {
					state = proto.JobPassed
				}
				row(state, name(g), fmt.Sprint(size), frames(lo), fmt.Sprintf("%.3f s", float64(lo)/perSecond(e.link, size)))
			}
		}
	}
	switch {
	case len(through) == 0 && !full:
		e.r.State, e.r.Text = proto.JobFailed, "Frames were lost at every speed."
	case len(through) == 0:
		e.r.Text = "The measurements are in the tables."
	case full:
		e.r.State, e.r.Text = proto.JobPassed, fmt.Sprintf("Full speed of %s with every frame size.", Mb(e.link))
	default:
		e.r.Text = fmt.Sprintf("At least %.1f %% of %s with every frame size.", lowest, Mb(e.link))
	}
	return nil
}

// burst sends n frames as fast as the link takes them, or the speed limit.
func (e *engine) burst(g []way, size int, n uint64) ([]outcome, error) {
	f := e.flow(size, e.link)
	d := time.Duration(float64(n) / f.Rate * 1e9)
	f.Rate = float64(n) / d.Seconds()
	e.done -= d.Seconds() // the plan counts bursts by themselves
	o, err := e.trial(g, []Flow{f}, max(d, 20*time.Millisecond))
	e.done += .6
	return o, err
}

// ---- ITU-T Y.1564 ----

// dataMb is a speed of frame data, without the gaps between the frames.
func (o *outcome) dataMb(i int) float64 {
	return float64(o.got.Services[i].Frames) * float64(o.flows[i].Size) * 8 * 1000 / float64(max(o.sent[i].NS, 1))
}

func (e *engine) y1564() error {
	t, groups, d := e.t, e.ways(), time.Duration(e.t.Seconds)*sec
	steps := 0
	for _, s := range t.Services {
		if steps += 4; s.EIR > 0 {
			steps++
		}
		if s.Police {
			steps++
		}
	}
	e.plan = float64(steps*len(groups))*d.Seconds() + float64(t.Perform*len(groups))
	sum := 0.0
	flow := func(s *proto.NetService, mb float64) Flow {
		probe := 10
		if mb < 5 {
			probe = 50
		}
		return Flow{Size: s.Size, Rate: mb * 1e6 / 8 / float64(s.Size), VLAN: s.VLAN, Prio: s.Priority, Probe: probe}
	}
	wire := func(f Flow) float64 { return wireMb(f.Rate, f.Size, 1e9) }
	row := e.table("Services", "Rates count the data of the frames, without the gaps between them.", 1, "Service", "Committed rate", "Excess rate", "Frame size", "VLAN", "Priority", "Allowed loss", "Allowed delay", "Allowed variation")
	for i := range t.Services {
		s := &t.Services[i]
		vlan := "none"
		if s.VLAN > 0 {
			vlan = fmt.Sprint(s.VLAN)
		}
		row("", s.Name, Mb(s.CIR), Mb(s.EIR), fmt.Sprint(s.Size), vlan, fmt.Sprint(s.Priority), percent(s.MaxLoss), ms(s.MaxDelay), ms(s.MaxVar))
		sum += wire(flow(s, s.CIR))
		if top := wire(flow(s, s.CIR+s.EIR)); top > e.link {
			return fmt.Errorf("%s needs %s on the wire, more than the %s of this test", s.Name, Mb(top), Mb(e.link))
		}
	}
	if sum > e.link {
		return fmt.Errorf("the committed rates need %s on the wire together, more than the %s of this test", Mb(sum), Mb(e.link))
	}
	bad := []string{}
	check := func(s *proto.NetService, o *outcome, i int) (bool, []string) {
		c := &o.got.Services[i]
		loss, del, v := o.lossOf(i), o.delay[i], c.variation()
		ok := loss <= s.MaxLoss && del.Max >= 0 && del.Avg <= s.MaxDelay && v <= s.MaxVar
		return ok, []string{Mb(o.dataMb(i)), percent(loss), ms(del.Avg), ms(del.Max), ms(v), frames(c.Late)}
	}
	row = e.table("Service configuration test", "Each service by itself, in steps.", 3, "Service", "Direction", "Step", "Received", "Lost", "Delay, average", "Delay, largest", "Variation", "Out of order")
	for i := range t.Services {
		s := &t.Services[i]
		for _, g := range groups {
			type step struct {
				name string
				mb   float64
				kind int // 0 committed, 1 excess, 2 policing
			}
			l := []step{{"25 %", s.CIR * .25, 0}, {"50 %", s.CIR * .5, 0}, {"75 %", s.CIR * .75, 0}, {"100 % (committed)", s.CIR, 0}}
			if s.EIR > 0 {
				l = append(l, step{"Committed + excess", s.CIR + s.EIR, 1})
			}
			if s.Police {
				over := s.CIR + s.EIR*1.25
				if s.EIR == 0 {
					over = s.CIR * 1.25
				}
				l = append(l, step{"Policing", over, 2})
			}
			for _, x := range l {
				e.step = fmt.Sprintf("%s, %s, %s", s.Name, g[0].name, x.name)
				f := flow(s, x.mb)
				if wire(f) > e.link {
					for _, w := range g {
						row("", s.Name, w.id, x.name, "not possible at the speed of this link", "", "", "", "", "")
					}
					e.done += d.Seconds()
					continue
				}
				o, err := e.trial(g, []Flow{f}, d)
				if err != nil {
					return err
				}
				failed := false
				for k, w := range g {
					ok, cells := check(s, &o[k], 0)
					state := verdict(ok)
					switch got := o[k].dataMb(0); x.kind {
					case 1: // the excess may get lost, the committed part may not
						if state = ""; got < s.CIR*.99 {
							state = proto.JobFailed
						}
					case 2:
						state = verdict(got <= (s.CIR+s.EIR)*1.05 && got >= s.CIR*.99)
					}
					if state == proto.JobFailed {
						failed = true
						bad = append(bad, fmt.Sprintf("%s, %s, %s", s.Name, w.name, x.name))
					}
					row(state, append([]string{s.Name, w.id, x.name}, cells...)...)
				}
				if failed && x.kind == 0 {
					break // faster doesn't get better
				}
			}
		}
	}
	if len(bad) > 0 {
		e.r.State = proto.JobFailed
		e.r.Text = "Not within the limits: " + strings.Join(bad[:min(len(bad), 3)], "; ")
		if len(bad) > 3 {
			e.r.Text += fmt.Sprintf(" and %d more", len(bad)-3)
		}
		e.r.Text += "."
		if t.Perform > 0 {
			e.r.Notes = append(e.r.Notes, "The performance test was left out, because the configuration test failed.")
		}
		return nil
	}
	if t.Perform > 0 {
		row = e.table("Service performance test", "All services at once at their committed rate, for "+span(time.Duration(t.Perform)*sec)+".", 2, "Service", "Direction", "Received", "Lost", "Delay, average", "Delay, largest", "Variation", "Out of order", "Available")
		for _, g := range groups {
			e.step = "Performance test, " + g[0].name
			var l []Flow
			for i := range t.Services {
				l = append(l, flow(&t.Services[i], t.Services[i].CIR))
			}
			o, err := e.trial(g, l, time.Duration(t.Perform)*sec)
			if err != nil {
				return err
			}
			for k, w := range g {
				for i := range t.Services {
					s := &t.Services[i]
					ok, cells := check(s, &o[k], i)
					if !ok {
						bad = append(bad, s.Name+", "+w.name)
					}
					away := 0.0 // a break of ten seconds and more counts as not available
					if g := float64(o[k].got.Services[i].Gap) / 1e9; g >= 10 {
						away = g
					}
					row(verdict(ok), append([]string{s.Name, w.id}, append(cells, trim(100-away/float64(t.Perform)*100, 3)+" %")...)...)
				}
			}
		}
	}
	if len(bad) > 0 {
		e.r.State, e.r.Text = proto.JobFailed, "Not within the limits in the performance test: "+strings.Join(bad, "; ")+"."
		return nil
	}
	e.r.State, e.r.Text = proto.JobPassed, "All services are within their limits."
	return nil
}

// span writes a duration.
func span(d time.Duration) string {
	switch {
	case d >= 2*time.Hour:
		return fmt.Sprintf("%s hours", trim(d.Hours(), 1))
	case d >= 2*time.Minute:
		return fmt.Sprintf("%s minutes", trim(d.Minutes(), 1))
	}
	return fmt.Sprintf("%.0f seconds", d.Seconds())
}

// ---- the bit error test ----

func (e *engine) bert() error {
	t, groups, d := e.t, e.ways(), time.Duration(e.t.Seconds)*sec
	e.plan = float64(len(groups)) * d.Seconds()
	e.r.Facts = append(e.r.Facts, [2]string{"Bit pattern", fmt.Sprintf("2^%d-1", t.Pattern)}, [2]string{"Frame size", fmt.Sprintf("%d bytes", t.Sizes[0])}, [2]string{"Speed", fmt.Sprintf("%s %% of the link", trim(t.Percent, 1))})
	row := e.table("Result", "", 1, "Direction", "Bits received", "Wrong bits", "Bit error ratio", "Lost frames", "Damaged frames", "Out of order", "Longest break", "Delay")
	good := true
	for _, g := range groups {
		name := g[0].name
		if len(g) > 1 {
			name = "both ways at once"
		}
		e.step = "Bit error test, " + name
		f := e.flow(t.Sizes[0], e.link*t.Percent/100)
		f.Pattern, f.Probe = t.Pattern, 50
		o, err := e.trial(g, []Flow{f}, d)
		if err != nil {
			return err
		}
		for i, w := range g {
			x := &o[i]
			c := &x.got.Services[0]
			ber := "no frames"
			n := float64(c.Frames) * float64(f.pattern()) * 8
			if n > 0 {
				if ber = fmt.Sprintf("below %.0e", 1/n); c.Bits > 0 {
					ber = fmt.Sprintf("%.1e", float64(c.Bits)/n)
				}
			}
			// Frames that were lost in this PC are no errors of the network.
			pc := x.got.Drops + x.got.NIC.Missed
			ok := c.Frames > 0 && c.Bits == 0 && x.lost(0) <= pc && x.got.NIC.CRC == 0
			good = good && ok
			row(verdict(ok), w.id, fmt.Sprintf("%.3g", n), frames(c.Bits), ber, fmt.Sprintf("%s (%s)", frames(x.lost(0)), percent(x.lossOf(0))), frames(x.got.NIC.CRC), frames(c.Late), ms(float64(c.Gap)/1e6), ms(x.delay[0].Avg))
		}
	}
	e.r.Notes = append(e.r.Notes, "A network adapter throws away a damaged frame, and a switch does too. So bit errors on a cable show as lost and damaged frames here, and wrong bits only when something changes a frame on its way.")
	if good {
		e.r.State, e.r.Text = proto.JobPassed, "No errors in "+span(d)+" each way."
		if len(groups) == 1 {
			e.r.Text = "No errors in " + span(d) + "."
		}
	} else {
		e.r.State, e.r.Text = proto.JobFailed, "There were errors. The table has the details."
	}
	return nil
}
