package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// One command for many clients. Every client goes its own way in a goroutine
// and gets a result of its own.

// What a command can do.
const (
	bulkBoot       = "boot"     // set what the clients boot, and restart them if wanted
	bulkRestart    = "restart"  // as they would start anyway
	bulkPowerOff   = "poweroff" //
	bulkWake       = "wake"
	bulkVMStart    = "vm-start"
	bulkVMShutdown = "vm-shutdown"
	bulkVMStop     = "vm-stop" // like pulling the plug
	bulkCTStart    = "ct-start"
	bulkCTStop     = "ct-stop"
	bulkDeploy     = "deploy" // give the clients the VM of a profile and start it
)

// choiceLocal stands for each client's own system, wherever that is.
const choiceLocal = "local"

type bulkRequest struct {
	Targets
	Action  string `json:"action"`
	Choice  string `json:"choice"`  // for boot a choice of the boot menu or choiceLocal, for vm-start a VM profile, a VM that the clients have or "" for the usual VM, for containers choiceCT and a profile
	Every   bool   `json:"every"`   // boot only: for every start, not just the next one
	StartVM bool   `json:"startVm"` // boot only, with the QEMU hypervisor: turn on "start with the PC" of the usual VM
	Restart bool   `json:"restart"` // boot only: restart the clients now
	Wake    bool   `json:"wake"`    // turn on clients that are off, when they have to start
	Force   bool   `json:"force"`   // stop a VM that does not shut down in time
	Gap     int    `json:"gap"`     // seconds between two clients
	Fresh   bool   `json:"fresh"`   // deploy only: new copies of the root image, without what was changed
}

func (r *bulkRequest) validate(st *State) error {
	if err := st.checkTargets(&r.Targets); err != nil {
		return err
	}
	if r.Gap < 0 || r.Gap > 600 {
		return errors.New("the time between two clients must be between 0 and 600 seconds")
	}
	if r.Action == bulkVMStart && r.Choice != "" && st.profile(strings.TrimPrefix(r.Choice, choiceVM)) == nil && !st.allHave(r) {
		return errors.New("that VM does not exist any more")
	}
	switch r.Action {
	case bulkBoot, bulkRestart, bulkPowerOff, bulkWake, bulkVMStart, bulkVMShutdown, bulkVMStop:
		return nil
	case bulkCTStart, bulkCTStop:
		if st.ctProfile(strings.TrimPrefix(r.Choice, choiceCT)) == nil {
			return errors.New("choose a container profile")
		}
		return nil
	case bulkDeploy:
		if st.profile(strings.TrimPrefix(r.Choice, choiceVM)) == nil {
			return errors.New("choose a VM profile")
		}
		r.Every, r.StartVM = true, true
		return nil
	}
	return errors.New("unknown command")
}

// bulkWaits are the limits for what a client may take.
type bulkWaits struct{ shutdown, start, off, fallback, vm, poll, gap, wake time.Duration }

var defaultBulkWaits = bulkWaits{shutdown: 3 * time.Minute, start: 15 * time.Minute, off: 10 * time.Minute, fallback: 90 * time.Second, vm: 150 * time.Second, poll: time.Second, gap: 10 * time.Second, wake: 5 * time.Minute}

// bulkRun is one command and what became of it on each client.
type bulkRun struct {
	ID      string      `json:"id"`
	What    string      `json:"what"`
	At      time.Time   `json:"at"`
	Running bool        `json:"running"`
	Items   []*bulkItem `json:"items"`

	req    bulkRequest
	cancel func()
}

type bulkItem struct {
	Client int    `json:"client"`
	Name   string `json:"name"`
	State  string `json:"state"` // of the Job constants
	Step   string `json:"step"`
	Error  string `json:"error"`
}

const keptRuns = 10

type bulkState struct {
	mu   sync.Mutex
	runs []*bulkRun // oldest first
}

func (b *bulkState) view() []*bulkRun {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []*bulkRun{}
	for _, r := range slices.Backward(b.runs) {
		x := *r
		x.Items = make([]*bulkItem, len(r.Items))
		for i, it := range r.Items {
			y := *it
			x.Items[i] = &y
		}
		out = append(out, &x)
	}
	return out
}

// mainLocal is the choice that starts the client's own system. Without a
// setting it is the only candidate there is.
func (c *Client) mainLocal() (string, error) {
	if c.MainDrive != "" {
		return c.MainDrive, nil
	}
	if c.startsLocally() && c.Orchestration != choiceUSB {
		return c.Orchestration, nil
	}
	if c.Deploy.installed() && c.Deploy.Disk != "" {
		return choiceDrive + c.Deploy.Disk, nil
	}
	if c.Inventory == nil {
		return "", errors.New("its drives are not known yet. Start it once into the QEMU hypervisor")
	}
	found := ""
	for i := range c.Inventory.Disks {
		d := &c.Inventory.Disks[i]
		if d.BootDrive || d.Transport == "usb" || !c.canStart(d) {
			continue
		}
		if found != "" {
			return "", errors.New("it has several drives with a system. Choose its main local drive in its boot menu")
		}
		found = choiceDrive + d.Path
	}
	if found == "" {
		return "", errors.New("no drive with a system was found on it")
	}
	return found, nil
}

func (c *Client) setMainDrive(choice string) error {
	if choice != "" {
		if !strings.HasPrefix(choice, choiceDrive) && !strings.HasPrefix(choice, choiceEFI) {
			return errors.New("the main local drive must be a drive of the client")
		}
		if err := c.checkChoice(choice); err != nil {
			return err
		}
	}
	c.MainDrive = choice
	return nil
}

// bulkChoice sets what one client boots.
func (s *State) bulkChoice(c *Client, r *bulkRequest) error {
	choice, err := r.Choice, error(nil)
	if choice == choiceLocal {
		if choice, err = c.mainLocal(); err != nil {
			return err
		}
	}
	if c.Waiting != nil {
		return errors.New("it restarts for a backup or restore")
	}
	if id, ok := strings.CutPrefix(choice, choiceVM); ok {
		if _, err := s.addProfile(c, id); err != nil {
			return err
		}
	}
	if showsDesktop(choice) {
		if err := s.addDesktop(c, choice); err != nil {
			return err
		}
	}
	if id, ok := strings.CutPrefix(choice, choiceCT); ok {
		if err := s.addCTProfile(c, id); err != nil {
			return err
		}
	}
	if err := c.checkChoice(choice); err != nil {
		return err
	}
	if r.StartVM && choice == OrchHypervisor { // a VM that was chosen itself starts anyway
		r := c.usualVM()
		if r == nil {
			return errNoVM
		}
		if !r.Config.AutoStart {
			c.startWithPC(r, true)
		}
	}
	if !r.Every {
		return c.setNext(choice)
	}
	c.setEvery(choice)
	if x := c.vmOf(choice); r.Action == bulkDeploy && x != nil && !c.showsSomething() {
		c.showLocally(x)
	}
	return nil
}

// allHave says that the command is for a VM that the chosen clients have themselves.
func (st *State) allHave(r *bulkRequest) bool {
	id, ok := strings.CutPrefix(r.Choice, choiceVM)
	return ok && len(r.Groups) == 0 && len(r.Clients) > 0 && !slices.ContainsFunc(r.Clients, func(n int) bool { c := st.client(n); return c == nil || c.vm(id) == nil })
}

func (r *bulkRequest) title(st *State) string {
	switch r.Action {
	case bulkBoot:
		what := "each client's own system"
		if r.Choice != choiceLocal {
			what = (&Client{}).choiceName(r.Choice)
			if p := st.profile(strings.TrimPrefix(r.Choice, choiceVM)); p != nil {
				what = "the VM profile " + p.Name
			}
			if d := st.desktop(r.Choice); d != nil {
				what = "the remote terminal " + d.Name
			}
			if p := st.ctProfile(strings.TrimPrefix(r.Choice, choiceCT)); p != nil {
				what = "the container profile " + p.Name
			}
		}
		when := "the next start"
		if r.Every {
			when = "every start"
		}
		if r.Restart {
			return "Restart and boot " + what + ", for " + when
		}
		return "Boot " + what + ", for " + when
	case bulkDeploy:
		what := "Deploy the VM profile "
		if r.Fresh {
			what = "Start fresh with the VM profile "
		}
		return what + st.profile(strings.TrimPrefix(r.Choice, choiceVM)).Name
	case bulkRestart:
		return "Restart"
	case bulkPowerOff:
		return "Shut down"
	case bulkWake:
		return "Turn on"
	case bulkVMStart:
		if p := st.profile(strings.TrimPrefix(r.Choice, choiceVM)); p != nil {
			return "Start the VM profile " + p.Name
		}
		return "Start VM"
	case bulkVMShutdown:
		return "Shut down VM"
	case bulkCTStart, bulkCTStop:
		name := ""
		if p := st.ctProfile(strings.TrimPrefix(r.Choice, choiceCT)); p != nil {
			name = " " + p.Name
		}
		if r.Action == bulkCTStart {
			return "Start container" + name
		}
		return "Stop container" + name
	}
	return "Stop VM"
}

// ---- what a client does now ----

// occupied says what must not be interrupted, apart from a VM.
func (a *agentConn) occupied() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch st := a.status; {
	case st == nil:
		return nil
	case st.Install != nil && st.Install.State == proto.InstallRunning:
		return errors.New("Windows is being installed on it")
	case st.SAN.Connected() > 0:
		return errors.New("other computers are connected to its drives over iSCSI")
	case st.Job.Running():
		return errors.New("a hardware test, a backup, a restore or a copy is running on it")
	}
	return nil
}

func (a *agentConn) vmState() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status == nil {
		return ""
	}
	for _, x := range a.status.Running() {
		if x.State != proto.VMPaused {
			return x.State
		}
	}
	return a.status.VM.State
}

// theirVM names the running VMs of a client for a plan.
func (a *agentConn) theirVM(one, many string) string {
	if len(a.running()) > 1 {
		return many
	}
	return one
}

// bulkPlan tells before a command what it means for one client.
func (s *Server) bulkPlan(st *State, c *Client, r *bulkRequest) (what string, err error) {
	a, win := s.hub.get(c.ID), s.win.pc(c.ID)
	var parts []string
	restart := r.Action == bulkRestart || r.Action == bulkBoot && r.Restart
	if r.Action == bulkDeploy {
		if err := st.bulkChoice(s.trial(c), r); err != nil {
			return "", err
		}
		return s.deployPlan(st, c, r)
	}
	if r.Action == bulkBoot {
		x := s.trial(c)
		if err := st.bulkChoice(x, r); err != nil {
			return "", err
		}
		choice := x.Orchestration
		if x.Next != nil {
			choice = x.Next.Choice
		}
		parts = append(parts, "Boots "+x.choiceName(choice))
	}
	vm := a != nil && a.mode == proto.ModeHypervisor && a.vmState() != proto.VMStopped && a.vmState() != ""
	if restart || r.Action == bulkPowerOff {
		verb := "restarts"
		if !restart {
			verb = "turns off"
		}
		switch {
		case a != nil:
			if err := a.occupied(); err != nil {
				return "", err
			}
			if vm {
				parts = append(parts, a.theirVM("its VM shuts down first", "its VMs shut down first"))
			}
			if s.desktopBusy(c.ID) != nil {
				parts = append(parts, "its remote terminal is disconnected")
			}
			parts = append(parts, verb+" now")
		case win != nil:
			if c.Windows.running() != nil {
				return "", errors.New("a job is running on this PC")
			}
			if l := win.last(); l != nil && len(l.Users) > 0 {
				verb += " after one minute, " + strings.Join(l.Users, ", ") + " signed in"
			} else {
				verb += " now"
			}
			parts = append(parts, verb)
		case !restart:
			parts = append(parts, "not connected, nothing to do")
		case r.Wake:
			parts = append(parts, "not connected, gets a signal to turn on")
		default:
			return "", errors.New("it is not connected")
		}
	}
	hypervisor := func() error {
		if a == nil {
			return errors.New("it is not connected")
		}
		if a.mode != proto.ModeHypervisor {
			return errors.New("it does not run the QEMU hypervisor")
		}
		return nil
	}
	switch r.Action {
	case bulkWake:
		if a != nil || win != nil {
			return "Is on already", nil
		}
		return "Gets a signal to turn on", nil
	case bulkVMStart:
		if err := hypervisor(); err != nil {
			return "", err
		}
		if err := a.occupied(); err != nil {
			return "", err
		}
		what, want := "Starts its VM", noVM
		if x := c.usualVM(); x != nil {
			want = x.ID
		} else if !strings.HasPrefix(r.Choice, choiceVM) {
			return "", errNoVM
		}
		if id, ok := strings.CutPrefix(r.Choice, choiceVM); ok {
			x := *c // what is added here goes nowhere
			x.VMs = slices.Clone(c.VMs)
			if x.vm(id) == nil {
				if _, err := st.addProfile(&x, id); err != nil {
					return "", err
				}
			}
			what, want = "Starts "+x.vm(id).Name, id
			if vm && a.runs(id) == nil && !c.Several {
				return what + ", the VM that runs now shuts down first", nil
			}
		}
		if a.runs(want) != nil || vm && !c.Several {
			return "Its VM runs already", nil
		}
		return what, nil
	case bulkCTStart, bulkCTStop:
		if err := hypervisor(); err != nil {
			return "", err
		}
		id := strings.TrimPrefix(r.Choice, choiceCT)
		switch runs := a.ctRuns(id); {
		case r.Action == bulkCTStart && runs:
			return "The container runs already", nil
		case r.Action == bulkCTStop && !runs:
			return "The container does not run", nil
		case r.Action == bulkCTStop:
			return "Stops the container", nil
		case c.container(id) == nil:
			x := *c
			x.Containers = slices.Clone(c.Containers)
			if err := st.addCTProfile(&x, id); err != nil {
				return "", err
			}
			return "Gets the container and starts it", nil
		}
		return "Starts the container", nil
	case bulkVMShutdown, bulkVMStop:
		if err := hypervisor(); err != nil {
			return "", err
		}
		if !vm {
			return "Its VM is stopped already", nil
		}
		if r.Action == bulkVMStop {
			return "Stops its VM, unsaved work is lost", nil
		}
		return "Shuts down its VM", nil
	}
	out := strings.Join(parts, ", ")
	return strings.ToUpper(out[:1]) + out[1:], nil
}

// ---- running it ----

func (s *Server) startBulk(ctx context.Context, req bulkRequest) (string, error) {
	st := s.store.Get()
	if err := req.validate(st); err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(values(s.ctx, ctx))
	run := &bulkRun{ID: randomHex(8), What: req.title(st), At: time.Now(), Running: true, req: req, cancel: cancel}
	for _, c := range st.targets(req.Targets) {
		run.Items = append(run.Items, &bulkItem{Client: c.ID, Name: c.Name, State: proto.JobWaiting})
	}
	if len(run.Items) == 0 {
		cancel()
		return "", errors.New("there is no client in the chosen groups")
	}
	if req.Action == bulkBoot || req.Action == bulkDeploy {
		// All at once, because each change is written to the boot USB.
		errs := map[int]error{}
		err := s.store.Update(func(st *State) error {
			for _, it := range run.Items {
				if c := st.client(it.Client); c != nil {
					if errs[c.ID] = st.bulkChoice(c, &req); errs[c.ID] == nil {
						st.keepDesktops(c)
					}
				}
			}
			return nil
		})
		if err != nil {
			cancel()
			return "", err
		}
		s.changed()
		s.menuChanged(0)
		for _, it := range run.Items {
			if err := errs[it.Client]; err != nil {
				it.State, it.Error = proto.JobFailed, err.Error()
			} else if !req.Restart && req.Action == bulkBoot {
				it.State, it.Step = proto.JobPassed, "Saved"
			}
		}
	}
	s.bulk.mu.Lock()
	s.bulk.runs = append(s.bulk.runs, run)
	for i := 0; len(s.bulk.runs) > keptRuns && i < len(s.bulk.runs); {
		if s.bulk.runs[i].Running {
			i++
		} else {
			s.bulk.runs = slices.Delete(s.bulk.runs, i, i+1)
		}
	}
	s.bulk.mu.Unlock()
	ctx, task := s.events.begin(ctx, 0, fmt.Sprintf("Command for %s: %s", plural(len(run.Items), "client"), run.What))
	task.stopWith(cancel)
	each := apart(ctx) // what each client does is a task of its own

	var wg sync.WaitGroup
	n := 0
	for _, it := range run.Items {
		if it.State != proto.JobWaiting {
			s.events.add(each, it.Client, run.What, jobError(it.State, it.Error))
			continue
		}
		delay := time.Duration(n*req.Gap) * time.Second
		n++
		wg.Go(func() {
			set := func(f func()) { s.bulk.mu.Lock(); f(); s.bulk.mu.Unlock() }
			err := sleep(ctx, delay)
			ctx, one := s.events.begin(each, it.Client, run.What)
			step := func(t string) { set(func() { it.Step = t }); one.progress(0, t) }
			if err == nil {
				set(func() { it.State = proto.JobRunning })
				err = s.bulkOne(ctx, it.Client, &req, step)
			}
			set(func() {
				switch {
				case err == nil:
					it.State = proto.JobPassed
				case ctx.Err() != nil:
					it.State, it.Step = proto.JobCanceled, ""
				default:
					it.State, it.Step, it.Error = proto.JobFailed, "", err.Error()
				}
			})
			if err != nil && ctx.Err() != nil {
				err = errCanceledTask
			}
			one.end(err)
		})
	}
	go func() {
		wg.Wait()
		stopped := ctx.Err() != nil
		cancel()
		s.bulk.mu.Lock()
		run.Running = false
		failed := 0
		for _, it := range run.Items {
			if it.State == proto.JobFailed {
				failed++
			}
		}
		s.bulk.mu.Unlock()
		var err error
		if failed > 0 {
			err = fmt.Errorf("it failed on %d of %d clients. The Clients page says why", failed, len(run.Items))
		}
		if stopped {
			err = errCanceledTask
		}
		task.end(err)
	}()
	return run.ID, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// until asks again and again, and reports whether f was true in time.
func (s *Server) until(ctx context.Context, limit time.Duration, f func() bool) (bool, error) {
	for end := time.Now().Add(limit); ; {
		if f() {
			return true, nil
		}
		if time.Now().After(end) {
			return false, nil
		}
		if err := sleep(ctx, s.waits.poll); err != nil {
			return false, err
		}
	}
}

// vmDown shuts the VMs of a client down properly, or only the one that is given.
// Only with force they are stopped in the end.
func (s *Server) vmDown(ctx context.Context, id int, force bool, step func(string), only ...string) error {
	left := func() []proto.VMStatus {
		return slices.DeleteFunc(s.hub.get(id).running(), func(x proto.VMStatus) bool { return len(only) > 0 && !slices.Contains(only, x.VMID) })
	}
	stopped := func() bool {
		a := s.hub.get(id)
		return a != nil && a.vmState() != "" && len(left()) == 0
	}
	if s.hub.get(id) == nil {
		return errOffline
	}
	if stopped() {
		return nil
	}
	paused := slices.ContainsFunc(left(), func(x proto.VMStatus) bool { return x.State == proto.VMPaused })
	if paused && !force {
		return errors.New("its VM is paused, so it can't shut down")
	}
	asked := false
	for _, x := range left() {
		if x.State == proto.VMPaused {
			continue
		}
		step("Shutting down the VM")
		if err := s.vmCommand(ctx, id, x.VMID, "Shut down VM", proto.CmdVMShutdown); err != nil {
			return err
		}
		asked = true
	}
	if asked {
		if ok, err := s.until(ctx, s.waits.shutdown, stopped); ok || err != nil {
			return err
		}
		if !force {
			return fmt.Errorf("its VM did not shut down within %d minutes", int(s.waits.shutdown.Minutes()))
		}
	}
	step("Stopping the VM")
	for _, x := range left() {
		if err := s.vmCommand(ctx, id, x.VMID, "Stop VM", proto.CmdVMStop); err != nil {
			return err
		}
	}
	ok, err := s.until(ctx, 30*time.Second, stopped)
	if err == nil && !ok {
		err = errors.New("its VM did not stop")
	}
	return err
}

func (s *Server) bulkOne(ctx context.Context, id int, r *bulkRequest, step func(string)) error {
	c := s.store.Get().client(id)
	if c == nil {
		return errors.New("it was deleted")
	}
	if s.held(id) {
		return errHeld
	}
	a, win := s.hub.get(id), s.win.pc(id)
	needVM := func() error {
		if a == nil {
			return errOffline
		}
		if a.mode != proto.ModeHypervisor {
			return errors.New("it does not run the QEMU hypervisor")
		}
		return a.occupied()
	}
	switch r.Action {
	case bulkDeploy:
		if done, err := s.deployOne(ctx, c, a, r, step); done || err != nil {
			return err
		}
	case bulkVMStart:
		if err := needVM(); err != nil {
			return err
		}
		vm := noVM
		if x := c.usualVM(); x != nil {
			vm = x.ID
		} else if !strings.HasPrefix(r.Choice, choiceVM) {
			return errNoVM
		}
		if p, ok := strings.CutPrefix(r.Choice, choiceVM); ok {
			if c.vm(p) == nil {
				err := s.store.Update(func(st *State) error {
					c := st.client(id)
					if c == nil {
						return errors.New("it was deleted")
					}
					_, err := st.addProfile(c, p)
					return err
				})
				if err != nil {
					return err
				}
				s.changed()
				s.menuChanged(id)
			}
			vm = p
			if a.vmRuns() && a.runs(vm) == nil && !c.Several {
				if err := s.vmDown(ctx, id, r.Force, step); err != nil {
					return err
				}
			}
		}
		if a.runs(vm) != nil || a.vmRuns() && !c.Several {
			step("It was running already")
			return nil
		}
		step("Starting the VM")
		if err := s.startVMByID(ctx, id, vm); err != nil {
			return err
		}
		step("VM started")
		if x := s.store.Get().client(id); x != nil && x.copying() {
			step("Its disk is being copied, the VM starts after that")
		}
		return nil
	case bulkCTStart, bulkCTStop:
		if err := needVM(); err != nil {
			return err
		}
		ct := strings.TrimPrefix(r.Choice, choiceCT)
		if runs := a.ctRuns(ct); runs == (r.Action == bulkCTStart) {
			step(map[bool]string{true: "It was running already", false: "It was stopped already"}[runs])
			return nil
		}
		if r.Action == bulkCTStop {
			step("Stopping the container")
			if err := s.stopContainer(ctx, id, ct, false); err != nil {
				return err
			}
			step("Container stopped")
			return nil
		}
		if c.container(ct) == nil {
			if err := s.store.Update(func(st *State) error {
				if c := st.client(id); c != nil {
					return st.addCTProfile(c, ct)
				}
				return errors.New("it was deleted")
			}); err != nil {
				return err
			}
			s.changed()
			s.menuChanged(id)
		}
		step("Starting the container")
		if err := s.startContainer(ctx, id, ct); err != nil {
			return err
		}
		step("Container started")
		return nil
	case bulkVMShutdown, bulkVMStop:
		if err := needVM(); err != nil {
			return err
		}
		if a.vmState() == proto.VMStopped {
			step("It was stopped already")
			return nil
		}
		var err error
		if r.Action == bulkVMStop {
			for _, x := range a.running() {
				err = errors.Join(err, s.vmCommand(ctx, id, x.VMID, "Stop VM", proto.CmdVMStop))
			}
		} else {
			err = s.vmDown(ctx, id, r.Force, step)
		}
		if err == nil {
			step("VM stopped")
		}
		return err
	case bulkPowerOff:
		if a == nil && win == nil {
			step("It was not connected, so nothing was done")
			return nil
		}
		if err := s.leave(ctx, id, false, r.Force, step); err != nil {
			return err
		}
		step("Turning off")
		ok, err := s.until(ctx, s.waits.off, func() bool { return s.hub.get(id) == nil && s.win.pc(id) == nil })
		if err == nil && !ok {
			err = errors.New("it is still on")
		}
		if err == nil {
			step("Turned off")
		}
		return err
	case bulkWake:
		if a != nil || win != nil {
			step("It was on already")
			return nil
		}
	}

	// From here on the client has to start.
	began, want := time.Now(), c.Orchestration
	if c.Next != nil {
		want = c.Next.Choice
	}
	if a != nil || win != nil {
		if err := s.leave(ctx, id, true, r.Force, step); err != nil {
			return err
		}
		step("Restarting")
	} else if r.Action == bulkWake || r.Wake {
		how, err := s.wake(ctx, c)
		s.events.add(ctx, id, wakeWord(how), err)
		if err != nil {
			return err
		}
		step("Signal to turn on was sent, waiting for the client")
	} else {
		return errors.New("it is not connected")
	}
	if err := s.awaitStart(ctx, id, began, want, a == nil && win == nil, step); err != nil {
		return err
	}
	vm := cmp.Or(c.vmOf(want), c.vmOf(r.Choice))
	if vm == nil && want == OrchHypervisor {
		vm = c.usualVM()
	}
	if (r.Action == bulkDeploy || r.Action == bulkBoot && (r.StartVM || c.vmOf(r.Choice) != nil)) && vm != nil {
		return s.awaitVM(ctx, c, vm, step)
	}
	return nil
}

// awaitVM waits for the VM that the client starts by itself after its start.
func (s *Server) awaitVM(ctx context.Context, c *Client, vm *ClientVM, step func(string)) error {
	step("Starting the VM " + vm.Name)
	limit := s.waits.vm
	if c.Menu.On {
		limit += time.Duration(c.Menu.Seconds) * time.Second // it counts down first
	}
	copies := false
	ok, err := s.until(ctx, limit, func() bool {
		a := s.hub.get(c.ID)
		if a == nil {
			return false
		}
		if x := s.store.Get().client(c.ID); x != nil && x.copying() { // that can take an hour
			copies = true
			return true
		}
		return a.runs(vm.ID) != nil
	})
	if err == nil && !ok {
		err = fmt.Errorf("it runs the QEMU hypervisor, but the VM %s did not start. The task list below says why", vm.Name)
	}
	if err == nil && copies {
		step("Its disk is being copied, the VM starts after that")
	} else if err == nil {
		step("Runs the VM " + vm.Name)
	}
	return err
}

// leave makes a client restart or turn off.
func (s *Server) leave(ctx context.Context, id int, restart, force bool, step func(string)) error {
	a := s.hub.get(id)
	if a == nil {
		return s.windowsPower(ctx, pcOf(id), restart, false) // refuses while a job runs
	}
	if err := a.occupied(); err != nil {
		return err
	}
	if err := s.lending(id); err != nil && !force {
		return err
	}
	if a.mode == proto.ModeHypervisor && a.vmState() != "" {
		if err := s.vmDown(ctx, id, force, step); err != nil {
			return err
		}
	}
	if restart {
		return s.command(ctx, id, "Restart client", proto.CmdReboot, nil, 30*time.Second)
	}
	return s.command(ctx, id, "Power off client", proto.CmdPowerOff, nil, 30*time.Second)
}

// awaitStart waits until the client shows up again in one way or another.
func (s *Server) awaitStart(ctx context.Context, id int, began time.Time, want string, woken bool, step func(string)) error {
	var own time.Time // when it asked to start a system of its own
	what := ""
	check := func() (bool, error) {
		c := s.store.Get().client(id)
		if c == nil {
			return false, errors.New("it was deleted")
		}
		// One that connects as waiting although it has more to do is about to restart again.
		if a := s.hub.get(id); a != nil && a.since.After(began) && (a.mode != proto.ModeInventory || clientMode(c) == a.mode) {
			if a.fallback || bootsLocally(want) {
				return false, errors.New("its own system could not be started, so it runs the QEMU hypervisor instead")
			}
			if showsDesktop(want) {
				step("Started, " + c.choiceName(want))
				return true, nil
			}
			step(map[string]string{proto.ModeHypervisor: "Runs the QEMU hypervisor", proto.ModeStorage: "Runs iSCSI storage", proto.ModeInventory: "Started and waits"}[a.mode])
			return true, nil
		}
		if w := s.win.pc(id); w != nil && w.since.After(began) {
			step("Runs " + s.runs(id))
			return true, nil
		}
		if l := c.LastStart; l != nil && l.At.After(began) && bootsLocally(l.Choice) && own.IsZero() {
			own, what = time.Now(), l.Name
			step("Starting " + what)
		}
		if !own.IsZero() && time.Since(own) > s.waits.fallback {
			step("Started " + what) // it did not come back as the hypervisor, and has no agent to say more
			return true, nil
		}
		return false, nil
	}
	var bad error
	ok, err := s.until(ctx, s.waits.start, func() bool {
		var ok bool
		ok, bad = check()
		return ok || bad != nil
	})
	switch {
	case err != nil:
		return err
	case bad != nil:
		return bad
	case !ok && woken:
		return errors.New("it did not start. Turning on over the network must be allowed in its BIOS. If it is on and runs its own system, it needs the agent")
	case !ok:
		return errors.New("it did not come back after the restart")
	}
	return nil
}

func (s *Server) bulkRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/bulk/plan", func(w http.ResponseWriter, r *http.Request) {
		var in bulkRequest
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		if err := in.validate(st); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		out := []bulkItem{}
		for _, c := range st.targets(in.Targets) {
			what, err := s.bulkPlan(st, c, &in)
			out = append(out, bulkItem{Client: c.ID, Name: c.Name, Step: what, Error: errText(err)})
		}
		writeJSON(w, map[string]any{"what": in.title(st), "items": out})
	})
	start := func(w http.ResponseWriter, r *http.Request, in bulkRequest) {
		id, err := s.startBulk(r.Context(), in)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	}
	mux.HandleFunc("POST /api/bulk", func(w http.ResponseWriter, r *http.Request) {
		var in bulkRequest
		if readJSON(w, r, &in) {
			start(w, r, in)
		}
	})
	find := func(w http.ResponseWriter, r *http.Request) *bulkRun {
		i := slices.IndexFunc(s.bulk.runs, func(x *bulkRun) bool { return x.ID == r.PathValue("id") })
		if i < 0 {
			httpError(w, http.StatusNotFound, errors.New("this command is not in the list any more"))
			return nil
		}
		return s.bulk.runs[i]
	}
	// Retry does the same for the clients on which it failed.
	mux.HandleFunc("POST /api/bulk/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		s.bulk.mu.Lock()
		run := find(w, r)
		var in bulkRequest
		if run != nil {
			in = run.req
			in.Targets = Targets{}
			for _, it := range run.Items {
				if (it.State == proto.JobFailed || it.State == proto.JobCanceled) && s.store.Get().client(it.Client) != nil {
					in.Clients = append(in.Clients, it.Client)
				}
			}
		}
		s.bulk.mu.Unlock()
		if run != nil {
			start(w, r, in)
		}
	})
	mux.HandleFunc("DELETE /api/bulk/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.bulk.mu.Lock()
		defer s.bulk.mu.Unlock()
		if run := find(w, r); run != nil {
			if run.Running {
				run.cancel()
			} else {
				s.bulk.runs = slices.DeleteFunc(s.bulk.runs, func(x *bulkRun) bool { return x == run })
			}
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}
