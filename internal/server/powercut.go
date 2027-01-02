package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A long power cut: machines shut down in order before the battery is empty, and start
// again when the power is back.

// PowerPlan says what a UPS supplies and when that shuts down.
type PowerPlan struct {
	On      bool  `json:"on"`
	Clients []int `json:"clients"` // that it supplies
	Server  bool  `json:"server"`  // it supplies this server too, which goes last

	// What comes first counts. 0 is for never.
	Minutes int `json:"minutes"` // on battery
	Charge  int `json:"charge"`  // percent that are left
	Left    int `json:"left"`    // minutes that are left, as the UPS says

	// Wake turns the clients on again once the power is back and the battery has WakeCharge percent.
	Wake       bool `json:"wake"`
	WakeCharge int  `json:"wakeCharge"`
	// Cut lets the UPS turn its output off after this server, and on again with the
	// power. Otherwise a server whose power came back in between would stay off.
	Cut bool `json:"cut"`
}

const (
	cmdCut   = "shutdown.return"
	cutDelay = 120 // seconds from the command until the output is off
	// With a small battery the limits for charge and time left can be reached at once. A flicker is not a reason to turn everything off.
	cutLeast = 30 * time.Second
)

func (p *PowerPlan) check(st *State, u *UPS) error {
	slices.Sort(p.Clients)
	p.Clients = slices.Compact(p.Clients)
	p.Clients = slices.DeleteFunc(p.Clients, func(id int) bool { return id == hostID || st.client(id) == nil })
	if p.Clients == nil {
		p.Clients = []int{}
	}
	if !p.On {
		return nil
	}
	switch {
	case p.Minutes < 0 || p.Minutes > 1440 || p.Charge < 0 || p.Charge > 95 || p.Left < 0 || p.Left > 1440:
		return errors.New("the limits for the shutdown are not valid")
	case p.Minutes == 0 && p.Charge == 0 && p.Left == 0:
		return errors.New("say when the machines shut down")
	case len(p.Clients) == 0 && !p.Server:
		return errors.New("choose which machines the UPS supplies")
	case p.WakeCharge < 0 || p.WakeCharge > 100:
		return errors.New("the charge for the start must be between 0 and 100 percent")
	case p.Cut && !p.Server:
		return errors.New("the UPS can only turn off its output when this server shuts down too")
	case u.reader() != 0 && slices.Contains(p.Clients, u.reader()) && !p.Server:
		return fmt.Errorf("the UPS is plugged into %s. If only that client shuts down, nobody sees anymore when the power is back. Let this server shut down too, or leave that client on", st.machineName(u.reader()))
	case p.Cut && !u.canCut():
		return errors.New("only a UPS that is plugged into this server by USB can turn off its output at the right time")
	}
	return nil
}

// PowerCut is what was shut down and has to start again. It survives a restart.
type PowerCut struct {
	UPS     []string  `json:"ups"` // the IDs of those that reached their limits
	Began   time.Time `json:"began"`
	Clients []int     `json:"clients"` // that were on
	Server  bool      `json:"server"`  // it went down too
	Done    bool      `json:"done"`    // all are off
}

// reached says why a UPS has reached the limits of its plan, or nothing.
func (s *Server) planReached(u *UPS, now time.Time) string {
	p, o := &u.Plan, s.timeline.lasting(u.source()+"/battery")
	x, good := s.upsNow(u.ID)
	if !p.On || o == nil || !x.onBattery { // after a restart the entry may be from before
		return ""
	}
	if p.Minutes > 0 && now.Sub(o.Time) >= time.Duration(p.Minutes)*time.Minute && (good || now.Sub(x.good) < 10*time.Minute) {
		return fmt.Sprintf("%d minutes on battery", p.Minutes)
	}
	if !good { // not because of old values
		return ""
	}
	if slices.Contains(strings.Fields(x.Vars["ups.status"]), "LB") {
		return "the battery is nearly empty"
	}
	if now.Sub(o.Time) < cutLeast {
		return ""
	}
	if c, err := strconv.ParseFloat(x.Vars["battery.charge"], 64); err == nil && p.Charge > 0 && c <= float64(p.Charge) {
		return fmt.Sprintf("the battery is at %.0f%%", c)
	}
	if r, err := strconv.ParseFloat(x.Vars["battery.runtime"], 64); err == nil && p.Left > 0 && r > 0 && r <= float64(p.Left*60) {
		return fmt.Sprintf("the battery lasts only %.0f more minutes", r/60)
	}
	return ""
}

// followPowerCut starts and ends what the plans ask for.
func (s *Server) followPowerCut(st *State, now time.Time) {
	s.cutMu.Lock()
	defer s.cutMu.Unlock()
	reached := map[string]bool{}
	why := ""
	for _, u := range st.UPS {
		if t := s.planReached(u, now); t != "" {
			reached[u.ID] = true
			if st.PowerCut == nil || !slices.Contains(st.PowerCut.UPS, u.ID) {
				why = u.Name + ": " + t
			}
		}
	}
	if s.cutting {
		return
	}
	if why != "" {
		// A machine with two supplies goes down only when both of its UPSs are at their limit.
		off := func(has func(*PowerPlan) bool) bool {
			n := 0
			for _, u := range st.UPS {
				if u.Plan.On && has(&u.Plan) {
					if n++; !reached[u.ID] {
						return false
					}
				}
			}
			return n > 0
		}
		cut := PowerCut{Began: now, Clients: []int{}}
		if c := st.PowerCut; c != nil {
			cut = *c
			cut.UPS, cut.Clients = nil, slices.Clone(c.Clients)
		}
		var down []int
		for _, c := range st.Clients {
			if !off(func(p *PowerPlan) bool { return slices.Contains(p.Clients, c.ID) }) || s.hub.get(c.ID) == nil && s.win.pc(c.ID) == nil {
				continue
			}
			if down = append(down, c.ID); !slices.Contains(cut.Clients, c.ID) {
				cut.Clients = append(cut.Clients, c.ID)
			}
		}
		for id := range reached {
			cut.UPS = append(cut.UPS, id)
		}
		slices.Sort(cut.UPS)
		cut.Server, cut.Done = off(func(p *PowerPlan) bool { return p.Server }), false
		if err := s.store.Update(func(st *State) error { st.PowerCut = &cut; return nil }); err != nil {
			log.Print("power cut: ", err) // it goes on, because the battery doesn't wait
		}
		s.cutting = true
		go s.shutDownAll(why, down, cut)
		return
	}
	if c := st.PowerCut; c != nil && len(reached) == 0 && s.powerBack(st, c, now) {
		s.cutting = true
		go s.startAll(st, c)
	}
}

// powerBack tells whether the clients can start again.
func (s *Server) powerBack(st *State, c *PowerCut, now time.Time) bool {
	again := s.started.After(c.Began) // this server has started since, so there is power here
	for _, id := range c.UPS {
		u := st.ups(id)
		if u == nil {
			continue
		}
		x, good := s.upsNow(id)
		if !good {
			if r := u.reader(); again && (now.Sub(s.started) > 10*time.Minute || r != 0 && slices.Contains(c.Clients, r) && s.hub.get(r) == nil) {
				continue // it can't be asked, or only after the client that reads it has started
			}
			return false
		}
		if x.onBattery || s.timeline.lasting(u.source()+"/battery") != nil {
			return false
		}
		if v, err := strconv.ParseFloat(x.Vars["battery.charge"], 64); err == nil && v < float64(u.Plan.WakeCharge) {
			return false
		}
	}
	return true
}

// restored tells that none of the UPSs that caused it is on battery anymore.
func (s *Server) restored(c *PowerCut) bool {
	for _, id := range c.UPS {
		if _, good := s.upsNow(id); s.timeline.lasting("ups:"+id+"/battery") != nil || !good {
			return false
		}
	}
	return true
}

const clientShutdown = 6 * time.Minute // VMs get three minutes, and the PC the rest

func (s *Server) shutDownAll(why string, down []int, cut PowerCut) {
	defer func() { s.cutMu.Lock(); s.cutting = false; s.cutMu.Unlock(); s.kickPower() }()
	st := s.store.Get()
	s.timeline.add(Moment{Kind: MomentPower, Level: levelWarn, Text: "Shutdown because of the power cut: " + why, Detail: cutDetail(st, down, cut.Server)})
	ctx, t := s.events.begin(s.ctx, 0, "Shut down because of the power cut")
	t.note(why)
	// The client that reads a UPS goes after the others.
	var failed []string
	for _, last := range []bool{false, true} {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, id := range down {
			if st.readsUPS(id) != last {
				continue
			}
			wg.Go(func() {
				cctx, cancel := context.WithTimeout(ctx, clientShutdown)
				defer cancel()
				if err := s.emergencyOff(cctx, id); err != nil {
					mu.Lock()
					failed = append(failed, st.machineName(id)+": "+err.Error())
					mu.Unlock()
				}
			})
		}
		wg.Wait()
	}
	var err error
	if len(failed) > 0 {
		err = errors.New(strings.Join(failed, "; "))
	}
	if cut.Server && s.restored(&cut) { // it came back in the last minutes
		cut.Server = false
	}
	cut.Done = true
	s.store.Update(func(st *State) error { st.PowerCut = &cut; return nil })
	if !cut.Server {
		t.end(err)
		return
	}
	s.hostVMsDown(ctx)
	for _, id := range cut.UPS {
		if u := st.ups(id); u != nil && u.Plan.Cut {
			if e := s.upsDo(ctx, u, cmdCut); e != nil {
				s.events.add(ctx, 0, "Let "+u.Name+" turn off its output", e)
			} else {
				s.timeline.add(Moment{Kind: MomentPower, Level: levelWarn, Text: fmt.Sprintf("%s turns off its output in %d seconds, and on again with the power", u.Name, cutDelay), Source: u.source()})
			}
		}
	}
	s.timeline.add(Moment{Kind: MomentServer, Level: levelWarn, Text: "This server shuts down because of the power cut"})
	t.end(err)
	s.leaveGuards()
	s.events.flush(true)
	if _, err := s.sys.run("systemctl", "poweroff"); err != nil {
		s.closing.Store(false)
		s.events.add(s.ctx, 0, "Shut down this server", err)
	}
	if !s.cfg.Dev {
		time.Sleep(time.Minute) // nothing else may begin now
	}
}

func cutDetail(st *State, down []int, server bool) string {
	var l []string
	for _, id := range down {
		l = append(l, st.machineName(id))
	}
	if server {
		l = append(l, "this server")
	}
	if len(l) == 0 {
		return "No machine of the plan was on."
	}
	return "In this order: " + strings.Join(l, ", ") + "."
}

// emergencyOff turns a client off whatever it does, because soon it has no power at all.
// A VM still gets its three minutes.
func (s *Server) emergencyOff(ctx context.Context, id int) error {
	ctx, t := s.events.begin(apart(ctx), id, "Shut down because of the power cut")
	err := func() error {
		a := s.hub.get(id)
		if a == nil {
			if s.win.pc(id) == nil {
				return nil // off already
			}
			return s.windowsPower(ctx, pcOf(id), false, true)
		}
		if a.mode == proto.ModeHypervisor && a.vmState() != "" {
			if err := s.vmDown(ctx, id, true, func(x string) { t.progress(0, x) }); err != nil {
				log.Print("power cut: ", err) // turning it off is still better
			}
		}
		if err := s.command(ctx, id, "Turn off", proto.CmdPowerOff, nil, 30*time.Second); err != nil && s.hub.get(id) != nil {
			return err
		}
		if ok, _ := s.until(ctx, 90*time.Second, func() bool { return s.hub.get(id) == nil }); !ok {
			return errors.New("it did not turn off in time")
		}
		return nil
	}()
	t.end(err)
	return err
}

// startAll turns the clients on again.
func (s *Server) startAll(old *State, cut *PowerCut) {
	defer func() { s.cutMu.Lock(); s.cutting = false; s.cutMu.Unlock() }()
	wake := slices.ContainsFunc(old.UPS, func(u *UPS) bool { return slices.Contains(cut.UPS, u.ID) && u.Plan.Wake })
	n := 0
	if wake && len(cut.Clients) > 0 {
		ctx, t := s.events.begin(s.ctx, 0, "Start the machines after the power cut")
		// One that reads a UPS starts first, to tell whether the power really is back.
		slices.SortStableFunc(cut.Clients, func(a, b int) int {
			if x, y := old.readsUPS(a), old.readsUPS(b); x != y {
				if x {
					return -1
				}
				return 1
			}
			return 0
		})
		for _, id := range cut.Clients {
			c := s.store.Get().client(id)
			if c == nil || s.hub.get(id) != nil || s.win.pc(id) != nil {
				continue
			}
			if n > 0 && sleep(ctx, s.waits.gap) != nil { // one after the other, for the sake of the fuses
				break
			}
			n++
			for range 3 { // the switch may still be starting
				how, err := s.wake(ctx, c)
				s.events.add(apart(ctx), id, wakeWord(how), err)
				if ok, _ := s.until(ctx, s.waits.wake, func() bool { return s.hub.get(id) != nil || s.win.pc(id) != nil }); ok || ctx.Err() != nil {
					break
				}
			}
		}
		t.end(nil)
	}
	s.timeline.add(Moment{Kind: MomentPower, Level: levelGood, Text: "The power is back for good, " + plural(n, "client") + " started again"})
	s.store.Update(func(st *State) error { st.PowerCut = nil; return nil })
}

// readsUPS tells whether a UPS is plugged into this client.
func (s *State) readsUPS(id int) bool {
	return slices.ContainsFunc(s.UPS, func(u *UPS) bool { return u.USB != nil && u.USB.From == id })
}
