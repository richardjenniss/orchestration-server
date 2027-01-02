package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

// Root images: the disk of a VM whose Windows was prepared with sysprep. VMs of
// other clients start from copies of it. Where the image and the copy are in
// the same place, a copy holds only what differs from the image.

type RootImage struct {
	ID       string          `json:"id"` // "i" and 8 hex digits
	Name     string          `json:"name"`
	Versions []*ImageVersion `json:"versions"` // oldest first
}

// States of an image version and of a copy.
const (
	imageWaits  = "waiting" // for the VM to shut down
	imageCopies = "copying"
	imageReady  = "ready"
	imageFailed = "failed"
)

// ImageVersion never changes once it is ready, because copies build on it.
type ImageVersion struct {
	N      int       `json:"n"`
	At     time.Time `json:"at"`
	State  string    `json:"state"`
	Error  string    `json:"error,omitempty"`
	Place  string    `json:"place"`
	File   string    `json:"file"`
	Bytes  uint64    `json:"bytes"`            // size of the disk
	Stored uint64    `json:"stored,omitempty"` // size of its file, when that is known
	System string    `json:"system,omitempty"` // the Windows on it
	From   string    `json:"from"`             // for people

	// What a VM needs to start from it.
	Firmware  string `json:"firmware"`
	Bus       string `json:"bus"`
	LocalTime bool   `json:"localTime"`
	Cores     int    `json:"cores"`
	MemoryMB  int    `json:"memoryMb"`
	TPM       string `json:"tpm,omitempty"`
	Secure    bool   `json:"secureBoot,omitempty"`

	// Until it is ready: which disk it is made from, and how.
	Client  int    `json:"client,omitempty"`
	VM      string `json:"vm,omitempty"`
	Disk    string `json:"disk,omitempty"`
	Sysprep bool   `json:"sysprep"` // it has to be a prepared Windows
	Job     string `json:"job,omitempty"`
	// The command that runs sysprep, when the Windows agent does that.
	WinClient int    `json:"winClient,omitempty"`
	WinVM     string `json:"winVm,omitempty"`
	WinJob    string `json:"winJob,omitempty"`
}

// DiskCopy is a client's own copy of an image. It stays on its version until
// somebody starts fresh.
type DiskCopy struct {
	ID       string    `json:"id"`     // "k" and 8 hex digits
	Client   int       `json:"client"` // 0 when that client was deleted
	Name     string    `json:"name"`   // of the client, kept for that case
	VM       string    `json:"vm"`
	Disk     string    `json:"disk"`
	Image    string    `json:"image"`
	Version  int       `json:"version"`
	Place    string    `json:"place"`
	File     string    `json:"file"`
	Linked   bool      `json:"linked"` // it holds only the differences
	Prepared bool      `json:"prepared"`
	State    string    `json:"state"`
	At       time.Time `json:"at"`
	Job      string    `json:"job,omitempty"`
	Start    bool      `json:"start,omitempty"` // the VM once it is copied
}

var (
	imageIDRE = regexp.MustCompile(`^i[0-9a-f]{8}$`)
	copyIDRE  = regexp.MustCompile(`^k[0-9a-f]{8}$`)
	volFileRE = regexp.MustCompile(`^((root-images|vm-copies)/)?[A-Za-z0-9][A-Za-z0-9_.-]{0,100}$`)
	notVolume = regexp.MustCompile(`[^A-Za-z0-9]+`)
)

const defaultComputer = "PC-{client}"

func (s *State) image(id string) *RootImage {
	for _, x := range s.Images {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (x *RootImage) version(n int) *ImageVersion {
	for _, v := range x.Versions {
		if v.N == n {
			return v
		}
	}
	return nil
}

// newest is the version that new copies are made from.
func (x *RootImage) newest() *ImageVersion {
	for _, v := range slices.Backward(x.Versions) {
		if v.State == imageReady {
			return v
		}
	}
	return nil
}

func (s *State) copyOf(client int, vm, disk string) *DiskCopy {
	for _, k := range s.Copies {
		if k.Client == client && k.VM == vm && k.Disk == disk {
			return k
		}
	}
	return nil
}

func (s *State) copyByID(id string) *DiskCopy {
	for _, k := range s.Copies {
		if k.ID == id {
			return k
		}
	}
	return nil
}

func (s *State) dropCopy(id string) {
	s.Copies = slices.DeleteFunc(s.Copies, func(k *DiskCopy) bool { return k.ID == id })
}

// copying tells that a job of this client has disks open.
func (c *Client) copying() bool { return c.Copy != nil && c.Copy.State == proto.JobRunning }

// ownVolume says what a volume of this server is, so that nobody deletes or
// writes to it as a file.
func (s *State) ownVolume(place, file string) string {
	for _, x := range s.Images {
		for _, v := range x.Versions {
			if v.Place == place && strings.EqualFold(v.File, file) {
				return "the root image " + x.Name
			}
		}
	}
	for _, k := range s.Copies {
		if k.Place == place && strings.EqualFold(k.File, file) {
			return "the copy of a root image for " + k.Name
		}
	}
	return ""
}

// placeFree refuses to remove a place that root images or VMs still need.
func (s *State) placeFree(id string) error {
	for _, x := range s.Images {
		for _, v := range x.Versions {
			if v.Place == id {
				return fmt.Errorf("the root image %s is on it", x.Name)
			}
		}
	}
	for _, k := range s.Copies {
		if k.Place == id {
			return fmt.Errorf("a disk of %s is on it, a copy of a root image", k.Name)
		}
	}
	uses := func(v *proto.VMConfig) bool {
		return slices.ContainsFunc(v.Disks, func(d proto.VMDisk) bool { return d.Kind == proto.DiskClone && d.Place == id })
	}
	for _, p := range s.Profiles {
		if uses(&p.Config) {
			return fmt.Errorf("the VM profile %s makes copies of a root image on it", p.Name)
		}
	}
	for _, c := range s.machines() {
		for _, r := range c.VMs {
			if uses(&r.Config) {
				return fmt.Errorf("a VM of %s makes copies of a root image on it", c.who())
			}
		}
	}
	return nil
}

// checkImages is for settings that come from a backup.
func (s *State) checkImages() error {
	bad := errors.New("its list of root images is damaged")
	ids := map[string]bool{}
	for _, p := range s.Pools {
		if p == nil || !poolIDRE.MatchString(p.ID) || ids[p.ID] {
			return errors.New("its list of thin storages is damaged")
		}
		ids[p.ID] = true
	}
	for _, x := range s.Images {
		if x == nil || !imageIDRE.MatchString(x.ID) || ids[x.ID] {
			return bad
		}
		ids[x.ID] = true
		for _, v := range x.Versions {
			if v == nil || !volFileRE.MatchString(v.File) {
				return bad
			}
		}
	}
	for _, k := range s.Copies {
		if k == nil || !copyIDRE.MatchString(k.ID) || ids[k.ID] || k.File != "" && !volFileRE.MatchString(k.File) {
			return bad
		}
		ids[k.ID] = true
	}
	return nil
}

// validateClone checks a disk that is a copy of a root image.
func (s *State) validateClone(d *proto.VMDisk) error {
	if d.CDROM {
		return errors.New("a CD/DVD drive needs an ISO file")
	}
	x := s.image(d.Image)
	if x == nil {
		return errors.New("choose a root image")
	}
	switch k := s.placeKind(d.Place); {
	case d.Place == "":
	case k == placeNone:
		return errors.New("the place for the copies is not there any more")
	case k == placeStorage && !s.storage(d.Place).forFiles():
		return fmt.Errorf("storage %q is only for backups", s.placeName(d.Place))
	}
	if d.Via != "" && d.Via != proto.SANiSCSI && d.Via != proto.SANNVMe {
		return errors.New("unknown connection to the thin storage")
	}
	if d.Answer != "" && s.answer(d.Answer) == nil {
		return errors.New("the saved Windows answers are not there any more")
	}
	d.Computer = strings.TrimSpace(d.Computer)
	if err := checkPlaceholders(d.Computer); err != nil {
		return err
	}
	if d.Computer != "" {
		if _, err := (&Client{ID: 100, Name: "client", StorageKey: "a", BootMAC: "a", UUID: "00000001-0000-0000-0000-000000000001", Inventory: &proto.Inventory{Serial: "a"}}).computerName(d.Computer); err != nil {
			return err
		}
	}
	return nil
}

// computerName is the one that a copied Windows gets.
func (c *Client) computerName(pattern string) (string, error) {
	n, err := c.expand(cmp.Or(pattern, defaultComputer))
	if err != nil {
		return "", err
	}
	if !unattend.ValidComputerName(n) {
		return "", fmt.Errorf("%q is not a possible computer name. It can have up to 15 letters, digits and dashes, and not only digits", n)
	}
	return strings.ToUpper(n), nil
}

// preparation is the answer file for the first start of a copy.
func (s *State) preparation(c *Client, d *proto.VMDisk) (*proto.Prepare, error) {
	n, err := c.computerName(d.Computer)
	if err != nil {
		return nil, err
	}
	var o *unattend.Options
	if a := s.answer(d.Answer); a != nil {
		o = &a.Options
	}
	b, err := unattend.RenderCopy(o, n)
	if err != nil {
		return nil, err
	}
	return &proto.Prepare{Answer: b}, nil
}

// planClone says how a client reaches its copy, which has to exist.
func (s *Server) planClone(st *State, c *Client, vm string, d proto.VMDisk) (*diskPlan, error) {
	o, ovm := st.origin(c, vm)
	k := st.copyOf(o.ID, ovm, d.ID)
	if k == nil || k.State != imageReady {
		return nil, errors.New("the copy of the root image is not ready yet")
	}
	p, err := s.planVolumeAs(st, c, st.namesFor(c, vm, k.Place), k.Place, k.File, d.Via, true)
	if err != nil {
		return nil, err
	}
	p.disk = d
	x := st.image(k.Image)
	if x == nil {
		return p, nil
	}
	p.source.Label = fmt.Sprintf("Copy of %s on %s", x.Name, st.placeName(k.Place))
	if v := x.version(k.Version); !k.Prepared && v != nil && v.Sysprep {
		if p.source.Prepare, err = st.preparation(o, &d); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// ---- making copies ----

// prepareCopies makes the copies that a VM still lacks. When one takes longer,
// because all of it has to be copied, later is true and the VM starts afterwards.
func (s *Server) prepareCopies(ctx context.Context, id int, vm string) (later bool, err error) {
	st := s.store.Get()
	c := st.client(id)
	o, _ := st.origin(c, vm)
	for _, d := range c.vm(vm).Config.Disks {
		if d.Kind != proto.DiskClone || o != c { // a guest brought its copies
			continue
		}
		if k := st.copyOf(id, vm, d.ID); k != nil {
			if k.State == imageReady {
				continue
			}
			// An attempt that came to nothing.
			if err := s.deleteCopy(k.ID); err != nil {
				return false, err
			}
		}
		later, err := s.makeCopy(ctx, st, c, vm, d)
		if later || err != nil {
			return later, err
		}
	}
	return false, nil
}

func (s *Server) makeCopy(ctx context.Context, st *State, c *Client, vm string, d proto.VMDisk) (later bool, err error) {
	x := st.image(d.Image)
	if x == nil {
		return false, errors.New("the root image of a drive was deleted. Change the drive under Hardware of the VM")
	}
	v := x.newest()
	if v == nil {
		return false, fmt.Errorf("the root image %s is not ready yet", x.Name)
	}
	if v.Sysprep { // better now than after a long copy
		if _, err := st.preparation(c, &d); err != nil {
			return false, err
		}
	}
	place := cmp.Or(d.Place, v.Place)
	if err := s.roomIn(st, place); err != nil {
		return false, err
	}
	kind := st.placeKind(place)
	clean := func(n string, max int) string {
		n = strings.Trim(notVolume.ReplaceAllString(n, "-"), "-")
		return strings.Trim(n[:min(len(n), max)], "-")
	}
	k := &DiskCopy{ID: "k" + randomHex(4), Client: c.ID, Name: c.Name, VM: vm, Disk: d.ID, Image: x.ID, Version: v.N, Place: place,
		Linked: place == v.Place && kind != placeSAN, State: imageCopies, At: time.Now(), Start: true}
	if kind != placeSAN {
		k.File = st.volumeFile(place, copyDir, clean(c.Name, 30)+"-"+cmp.Or(clean(x.Name, 30), "image")+"-"+randomHex(4))
	}
	if err := s.store.Update(func(st *State) error {
		if st.image(x.ID) == nil || st.image(x.ID).version(v.N) == nil {
			return errors.New("the root image was deleted")
		}
		st.Copies = append(st.Copies, k)
		return nil
	}); err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			s.deleteCopy(k.ID)
		}
	}()
	if k.Linked {
		if err := s.linkVolume(place, v.File, k.File); err != nil {
			return false, err
		}
		return false, s.updateCopy(k.ID, func(k *DiskCopy) { k.State, k.Start = imageReady, false })
	}
	if kind != placeSAN {
		if err := s.newVolume(place, k.File, v.Bytes); err != nil {
			return false, err
		}
	}
	st = s.store.Get()
	from, err := s.planVolume(st, c, v.Place, v.File, "", false)
	if err != nil {
		return false, err
	}
	to, err := s.planVolume(st, c, place, k.File, d.Via, true)
	if err != nil {
		return false, err
	}
	job := randomHex(8)
	if err := s.updateCopy(k.ID, func(k *DiskCopy) { k.Job = job }); err != nil {
		return false, err
	}
	err = s.startCopy(ctx, c.ID, from, to, proto.CopyDisk{ID: job, Bytes: v.Bytes, Blank: kind != placeSAN},
		"Copy the root image "+x.Name, kind == placeSAN)
	return err == nil, err
}

func (s *Server) updateCopy(id string, f func(*DiskCopy)) error {
	return s.store.Update(func(st *State) error {
		k := st.copyByID(id)
		if k == nil {
			return errors.New("the copy was deleted meanwhile")
		}
		f(k)
		return nil
	})
}

// startCopy lets a client copy one disk to another.
func (s *Server) startCopy(ctx context.Context, id int, from, to *diskPlan, req proto.CopyDisk, what string, checkSize bool) error {
	if s.held(id) {
		return errHeld
	}
	if err := s.busyWith(id, false); err != nil {
		return err
	}
	plans := []*diskPlan{from, to}
	if err := s.reserve(id, jobOwner, plans); err != nil {
		return err
	}
	err := func() error {
		st := s.store.Get()
		for _, p := range plans {
			s.complete(st, p)
		}
		if checkSize {
			n, err := s.diskBytes(ctx, id, to)
			if err != nil {
				return err
			}
			if n < req.Bytes {
				return fmt.Errorf("%s has %s, but the root image needs %s", to.source.Label, sizeText(n), sizeText(req.Bytes))
			}
		}
		req.From, req.Read, req.To = from.disk, proto.DiskSource{}, *to.source
		if from.source != nil {
			req.Read = *from.source
		}
		rec := &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobCopy}, File: what, Target: to.source.Label}
		return s.startJob(ctx, id, proto.CmdDiskCopy, what, req, rec)
	}()
	if err != nil {
		s.releaseUses(id, jobOwner)
	}
	return err
}

// diskBytes asks a client for the size of a disk that it can reach.
func (s *Server) diskBytes(ctx context.Context, id int, p *diskPlan) (uint64, error) {
	if p.disk.Kind == proto.DiskDrive {
		if x := s.store.Get().client(id).disk(p.disk.Path); x != nil {
			return x.SizeBytes, nil
		}
		return 0, errors.New("the drive is not in this client any more")
	}
	src := *p.source
	src.ReadOnly = true
	var info proto.DiskInfo
	err := s.askClient(ctx, id, proto.CmdDiskTest, src, time.Minute, &info)
	return info.Bytes, err
}

// copyDone is called when a client has finished a copy, or gave up.
func (s *Server) copyDone(id int, j *proto.JobStatus) {
	s.releaseUses(id, jobOwner)
	if s.moveDone(id, j) {
		return
	}
	ok := j.State == proto.JobPassed
	st := s.store.Get()
	for _, x := range st.Images {
		for _, v := range x.Versions {
			if v.Job != j.ID || v.State != imageCopies {
				continue
			}
			var err error
			if ok {
				err = s.sealVolume(v.Place, v.File)
			} else if err = errors.New(j.Error); j.State == proto.JobCanceled {
				err = errors.New("it was canceled")
			}
			stored := uint64(0)
			if err != nil {
				s.dropVolume(v.Place, v.File, true)
			} else {
				stored = s.volumeBytes(v.Place, v.File)
			}
			s.updateVersion(x.ID, v.N, func(v *ImageVersion) {
				v.State, v.Error, v.Job = imageReady, "", ""
				if v.At, v.Stored, v.System = time.Now(), stored, j.System; err != nil {
					v.State, v.Error = imageFailed, err.Error()
				}
			})
			s.events.add(s.ctx, 0, fmt.Sprintf("Root image %s, version %d", x.Name, v.N), err)
			return
		}
	}
	for _, k := range st.Copies {
		if k.Job != j.ID || k.State != imageCopies {
			continue
		}
		if !ok {
			if err := s.deleteCopy(k.ID); err != nil {
				s.events.add(s.ctx, id, "Delete an unfinished copy", err)
			}
			s.menuNote(id, "The VM was not started, because its disk could not be copied.")
			return
		}
		if s.updateCopy(k.ID, func(k *DiskCopy) { k.State, k.Job, k.Start = imageReady, "", false }) == nil && k.Start {
			s.startVMByID(s.ctx, id, k.VM)
		}
		return
	}
}

// deleteCopy deletes a client's copy and everything that was changed in it.
func (s *Server) deleteCopy(id string) error {
	k := s.store.Get().copyByID(id)
	if k == nil {
		return nil
	}
	// The record goes first, so that the file is nobody's any more, and comes back on failure.
	if err := s.store.Update(func(st *State) error { st.dropCopy(id); return nil }); err != nil {
		return err
	}
	if k.File == "" {
		return nil // on a SAN, which the next copy overwrites
	}
	if err := s.dropVolume(k.Place, k.File, false); err != nil {
		s.store.Update(func(st *State) error { st.Copies = append(st.Copies, k); return nil })
		return err
	}
	return nil
}

// freshCopies deletes copies that no running VM needs. The next start makes new ones.
func (s *Server) freshCopies(pick func(*DiskCopy) bool) (int, error) {
	st, n := s.store.Get(), 0
	for _, k := range st.Copies {
		if !pick(k) {
			continue
		}
		if c := st.client(k.Client); c != nil {
			if k.State == imageCopies && c.copying() {
				return n, fmt.Errorf("the disk of %s is being copied right now", k.Name)
			}
			if s.held(c.ID) || c.usesVMDisk() {
				return n, fmt.Errorf("a backup or restore works with the disks of %s now", c.who())
			}
			if c.vm(k.VM) != nil && s.runsVM(c.ID, k.VM) {
				return n, fmt.Errorf("the VM of %s is running, or that client was not shut down properly", k.Name)
			}
		}
		if err := s.deleteCopy(k.ID); err != nil {
			return n, fmt.Errorf("the disk of %s could not be deleted: %w", k.Name, err)
		}
		if err := s.store.Update(func(st *State) error { // a new system gets a new TPM
			if c := st.client(k.Client); c != nil && c.vm(k.VM) != nil {
				c.vm(k.VM).TPM = nil
			}
			return nil
		}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ---- making images ----

type imageRequest struct {
	Image   string `json:"image"` // a new version of this one
	Name    string `json:"name"`  // or a new image
	Client  int    `json:"client"`
	VM      string `json:"vm"`
	Disk    string `json:"disk"`
	Place   string `json:"place"`
	Sysprep bool   `json:"sysprep"`
	Run     bool   `json:"run"` // let the Windows agent in the VM run sysprep
}

func (s *State) imageName(id, n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || len(n) > 60 || unsafeText.MatchString(n) {
		return "", errors.New("give the root image a name of up to 60 letters, digits and spaces")
	}
	for _, x := range s.Images {
		if x.ID != id && strings.EqualFold(x.Name, n) {
			return "", errors.New("another root image already has that name")
		}
	}
	return n, nil
}

// agentIn finds the Windows agent in a VM. It can be listed as a client of its own.
func (s *Server) agentIn(st *State, v *proto.VMConfig) sysID {
	for _, c := range st.machines() {
		for _, id := range c.systems() {
			if id.inVM() && c.vm(id.VM).Config.UUID == v.UUID || !id.inVM() && c.UUID == v.UUID {
				if !c.win(id.VM).Linux && s.win.get(id) != nil {
					return id
				}
			}
		}
	}
	return sysID{}
}

// sysprepScript ends with the VM shut down, or says what is in the way.
const sysprepScript = `$ErrorActionPreference = 'Stop'
$dir = "$env:SystemRoot\System32\Sysprep"
Remove-Item -Force -ErrorAction SilentlyContinue "$dir\Sysprep_succeeded.tag", "$dir\Panther\setuperr.log"
# Sysprep refuses to run when a single user has Store apps that the others lack.
$shared = (Get-AppxProvisionedPackage -Online).DisplayName
Get-AppxPackage -AllUsers | Where-Object { -not $_.NonRemovable -and -not $_.IsFramework -and $_.SignatureKind -eq 'Store' -and $_.Name -notin $shared } | ForEach-Object {
	"Removing the app $($_.Name)"
	Remove-AppxPackage -AllUsers -Package $_.PackageFullName -ErrorAction SilentlyContinue
}
'Running sysprep'
Start-Process -Wait "$dir\sysprep.exe" '/generalize /oobe /quit /quiet'
if (-not (Test-Path "$dir\Sysprep_succeeded.tag")) {
	Get-Content "$dir\Panther\setuperr.log" -Tail 15 -ErrorAction SilentlyContinue
	Write-Error 'Sysprep failed. The lines above say why.'
}
'Sysprep is done. Windows shuts down.'
shutdown.exe /s /t 15
`

func (s *Server) requestImage(ctx context.Context, in imageRequest) (string, error) {
	st := s.store.Get()
	c := st.client(in.Client)
	if c == nil || c.vm(in.VM) == nil {
		return "", errors.New("that VM does not exist any more")
	}
	if g, _ := st.guestOf(c.ID, in.VM); g != nil || c.vm(in.VM).Home != nil {
		return "", errors.New("this VM is on another client than its own now. Return it first")
	}
	ref := c.vm(in.VM)
	d := ref.Config.Disk(in.Disk)
	if d == nil || d.CDROM {
		return "", errors.New("choose a drive of the VM")
	}
	switch k := st.placeKind(in.Place); {
	case k == placeNone:
		return "", errors.New("choose where to keep the root image")
	case k == placeSAN:
		return "", errors.New("a root image can't be kept on that connection, because this server can't make disks there. Copies can go there")
	case k == placeStorage && !st.storage(in.Place).forFiles():
		return "", fmt.Errorf("storage %q is only for backups", st.placeName(in.Place))
	}
	if err := s.roomIn(st, in.Place); err != nil {
		return "", err
	}
	a := s.hub.get(c.ID)
	if a == nil {
		return "", errOffline
	}
	if a.mode != proto.ModeHypervisor {
		return "", errors.New("this client is not running the QEMU hypervisor")
	}
	if err := a.occupied(); err != nil {
		return "", errors.New("this client is busy: " + err.Error())
	}
	if c.copying() {
		return "", errors.New("a disk is being copied on this client")
	}
	runs := s.runsVM(c.ID, in.VM)
	if n := len(a.running()); n > 1 || n == 1 && !runs {
		return "", errors.New("another VM runs on this client. Shut it down first")
	}
	v := &ImageVersion{N: 1, At: time.Now(), State: imageWaits, Place: in.Place, From: ref.Name + " of " + c.Name, Firmware: ref.Config.Firmware, Bus: d.Bus,
		LocalTime: ref.Config.LocalTime, Cores: ref.Config.Cores, MemoryMB: ref.Config.MemoryMB, TPM: ref.Config.TPM, Secure: ref.Config.SecureBoot, Client: c.ID, VM: in.VM, Disk: in.Disk, Sysprep: in.Sysprep}
	if in.Run {
		at := s.agentIn(st, &ref.Config)
		if v.WinClient, v.WinVM = at.Client, at.VM; at.Client == 0 || !runs || !in.Sysprep {
			return "", errors.New("the Windows agent in this VM is not connected. Run sysprep in the VM yourself")
		}
	}
	id := in.Image
	if err := s.store.Update(func(st *State) error {
		for _, x := range st.Images {
			for _, v := range x.Versions {
				if v.Client == c.ID && (v.State == imageWaits || v.State == imageCopies) {
					return errors.New("a root image is already being made on this client")
				}
			}
		}
		x := st.image(id)
		if id != "" && x == nil {
			return errors.New("that root image does not exist any more")
		}
		if x == nil {
			n, err := st.imageName("", in.Name)
			if err != nil {
				return err
			}
			x = &RootImage{ID: "i" + randomHex(4), Name: n}
			st.Images = append(st.Images, x)
			id = x.ID
		}
		for _, o := range x.Versions {
			v.N = max(v.N, o.N+1)
		}
		v.File = st.volumeFile(v.Place, imageDir, fmt.Sprintf("%s-v%d", id, v.N))
		x.Versions = append(x.Versions, v)
		return nil
	}); err != nil {
		return "", err
	}
	if in.Run {
		if err := s.queueWindows(ctx, []sysID{{v.WinClient, v.WinVM}}, "Sysprep for a root image", proto.WinJob{Kind: proto.WinCommand, Script: sysprepScript, Minutes: 60}); err != nil {
			s.failVersion(id, v.N, err)
			return "", err
		}
		job := ""
		if w := s.system(sysID{v.WinClient, v.WinVM}); w != nil {
			for _, r := range w.Jobs {
				if r.Name == "Sysprep for a root image" && r.open() {
					job = r.Job.ID
				}
			}
		}
		s.updateVersion(id, v.N, func(v *ImageVersion) { v.WinJob = job })
	}
	if !runs {
		go s.beginImage(ctx, id, v.N)
	}
	return id, nil
}

func (s *Server) updateVersion(id string, n int, f func(*ImageVersion)) error {
	return s.store.Update(func(st *State) error {
		if x := st.image(id); x != nil && x.version(n) != nil {
			f(x.version(n))
			return nil
		}
		return errors.New("the root image was deleted meanwhile")
	})
}

func (s *Server) failVersion(id string, n int, err error) {
	name := ""
	if x := s.store.Get().image(id); x != nil {
		name = x.Name
	}
	s.updateVersion(id, n, func(v *ImageVersion) { v.State, v.Error, v.Job = imageFailed, err.Error(), "" })
	s.events.add(s.ctx, 0, fmt.Sprintf("Root image %s, version %d", name, n), err)
}

// beginImage copies the disk once its VM is off.
func (s *Server) beginImage(ctx context.Context, id string, n int) {
	job, mine := randomHex(8), false
	if s.updateVersion(id, n, func(v *ImageVersion) {
		if v.State == imageWaits {
			v.State, v.Job, mine = imageCopies, job, true
		}
	}) != nil || !mine {
		return
	}
	st := s.store.Get()
	x := st.image(id)
	v := x.version(n)
	s.setStarting(v.Client, true) // keeps the disks reserved and the VM off
	defer s.setStarting(v.Client, false)
	err := func() error {
		c := st.client(v.Client)
		if c == nil || c.vm(v.VM) == nil || c.vm(v.VM).Config.Disk(v.Disk) == nil {
			return errors.New("the VM or its drive was removed")
		}
		from, err := s.planDisk(st, c, v.VM, *c.vm(v.VM).Config.Disk(v.Disk))
		if err != nil {
			return err
		}
		if from.source != nil {
			from.source.ReadOnly, from.source.Create, from.source.Prepare = true, 0, nil
		}
		if err := s.reserve(c.ID, jobOwner, []*diskPlan{from}); err != nil {
			return err
		}
		s.complete(st, from)
		size, err := s.diskBytes(ctx, c.ID, from)
		if err == nil && size == 0 {
			err = errors.New("the drive is empty")
		}
		if err == nil {
			err = s.updateVersion(id, n, func(v *ImageVersion) { v.Bytes = size })
		}
		if err == nil {
			err = s.newVolume(v.Place, v.File, size)
		}
		if err != nil {
			s.releaseUses(c.ID, jobOwner)
			return err
		}
		to, err := s.planVolume(s.store.Get(), c, v.Place, v.File, "", true)
		if err == nil {
			err = s.startCopy(ctx, c.ID, from, to, proto.CopyDisk{ID: job, Bytes: size, Blank: true, Sysprep: v.Sysprep}, "Make the root image "+x.Name, false)
		}
		if err != nil {
			s.releaseUses(c.ID, jobOwner)
			s.dropVolume(v.Place, v.File, true)
		}
		return err
	}()
	if err != nil {
		s.failVersion(id, n, err)
	}
}

// watchImages goes on with images that wait for something.
func (s *Server) watchImages() {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.checkWaitingImages()
	}
}

func (s *Server) checkWaitingImages() {
	st := s.store.Get()
	for _, x := range st.Images {
		for _, v := range x.Versions {
			c := st.client(v.Client)
			if v.State != imageWaits && v.State != imageCopies {
				continue
			}
			if c == nil {
				s.failVersion(x.ID, v.N, errors.New("the client was deleted"))
				continue
			}
			if v.State == imageCopies {
				// A restart of this server in the middle of something.
				if (c.Copy == nil || c.Copy.ID != v.Job) && !s.isStarting(c.ID) && time.Since(v.At) > 5*time.Minute {
					s.failVersion(x.ID, v.N, errors.New("it was interrupted"))
				}
				continue
			}
			if v.WinJob != "" {
				if _, r := st.client(v.WinClient).winJob(v.WinJob); r != nil && (r.Status.State == proto.JobFailed || r.Status.State == proto.JobCanceled) {
					out := strings.TrimSpace(r.Status.Output)
					if len(out) > 1500 {
						out = out[len(out)-1500:]
					}
					s.failVersion(x.ID, v.N, errors.New("sysprep did not finish in the VM. "+cmp.Or(out, r.Status.Error)))
					continue
				}
			}
			if a := s.hub.get(c.ID); a != nil && a.vmState() == proto.VMStopped && !s.isStarting(c.ID) {
				go s.beginImage(s.ctx, x.ID, v.N)
			}
		}
	}
}

func (s *Server) deleteVersion(id string, n int) error {
	st := s.store.Get()
	x := st.image(id)
	if x == nil || x.version(n) == nil {
		return errors.New("that root image does not exist any more")
	}
	v := *x.version(n)
	if c := st.client(v.Client); v.State == imageCopies && c != nil && c.copying() && c.Copy.ID == v.Job {
		return errors.New("it is being made right now. Cancel that first")
	}
	// The record goes first, so that no new copy can start from it.
	if err := s.store.Update(func(st *State) error {
		for _, k := range st.Copies {
			if k.Image == id && k.Version == n && (k.Linked || k.State != imageReady) {
				return fmt.Errorf("the disk of %s builds on it. Start that one fresh or delete it first", k.Name)
			}
		}
		x := st.image(id)
		if x == nil {
			return nil
		}
		rest := slices.DeleteFunc(slices.Clone(x.Versions), func(y *ImageVersion) bool { return y.N == n })
		if len(rest) == 0 {
			if err := st.imageFree(id); err != nil {
				return err
			}
			st.Images = slices.DeleteFunc(st.Images, func(y *RootImage) bool { return y.ID == id })
		}
		x.Versions = rest
		return nil
	}); err != nil {
		return err
	}
	if v.State == imageWaits || v.File == "" {
		return nil
	}
	if err := s.dropVolume(v.Place, v.File, true); err != nil && v.State == imageReady {
		s.store.Update(func(st *State) error {
			if y := st.image(id); y != nil {
				y.Versions = append(y.Versions, &v)
				slices.SortFunc(y.Versions, func(a, b *ImageVersion) int { return a.N - b.N })
			} else {
				st.Images = append(st.Images, &RootImage{ID: id, Name: x.Name, Versions: []*ImageVersion{&v}})
			}
			return nil
		})
		return err
	}
	return nil
}

// imageFree refuses to delete an image that VMs still start from.
func (s *State) imageFree(id string) error {
	uses := func(v *proto.VMConfig) bool {
		return slices.ContainsFunc(v.Disks, func(d proto.VMDisk) bool { return d.Kind == proto.DiskClone && d.Image == id })
	}
	for _, p := range s.Profiles {
		if uses(&p.Config) {
			return fmt.Errorf("the VM profile %s still uses this root image", p.Name)
		}
	}
	for _, c := range s.machines() {
		for _, r := range c.VMs {
			if uses(&r.Config) {
				return fmt.Errorf("the VM %s of %s still uses this root image", r.Name, c.who())
			}
		}
	}
	return nil
}

// ---- web interface ----

type poolView struct {
	Pool
	Live poolLive `json:"live"`
}

func (s *Server) poolViews(st *State) []poolView {
	out := []poolView{}
	for _, p := range st.Pools {
		out = append(out, poolView{*p, s.poolLive(p.ID)})
	}
	return out
}

func (s *Server) imageRoutes(mux *http.ServeMux) {
	s.imageBackupRoutes(mux)
	ok := map[string]bool{"ok": true}
	fail := func(w http.ResponseWriter, err error) { httpError(w, http.StatusConflict, err) }
	mux.HandleFunc("POST /api/images", func(w http.ResponseWriter, r *http.Request) {
		var in imageRequest
		if !readJSON(w, r, &in) {
			return
		}
		id, err := s.requestImage(r.Context(), in)
		if err != nil {
			fail(w, err)
			return
		}
		s.events.add(r.Context(), in.Client, "Root image requested", nil)
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("PUT /api/images/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		if readJSON(w, r, &in) && s.save(w, func(st *State) error {
			x := st.image(r.PathValue("id"))
			if x == nil {
				return errors.New("that root image does not exist any more")
			}
			n, err := st.imageName(x.ID, in.Name)
			if err == nil {
				x.Name = n
			}
			return err
		}) {
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/images/{id}/{version}", func(w http.ResponseWriter, r *http.Request) {
		n := 0
		fmt.Sscan(r.PathValue("version"), &n)
		name := ""
		if x := s.store.Get().image(r.PathValue("id")); x != nil {
			name = x.Name
		}
		err := s.deleteVersion(r.PathValue("id"), n)
		s.events.add(r.Context(), 0, fmt.Sprintf("Delete version %d of the root image %s", n, name), err)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok)
	})
	// Start fresh, or delete the disk of a VM that is gone.
	mux.HandleFunc("POST /api/copies/delete", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs []string `json:"ids"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		n, err := s.freshCopies(func(k *DiskCopy) bool { return slices.Contains(in.IDs, k.ID) })
		s.events.add(r.Context(), 0, fmt.Sprintf("Deleted %d copies of root images", n), err)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/new-clients", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Profile string `json:"profile"`
		}
		if readJSON(w, r, &in) && s.save(w, func(st *State) error {
			if in.Profile != "" && st.profile(in.Profile) == nil {
				return errors.New("that VM profile does not exist any more")
			}
			st.NewClients = in.Profile
			return nil
		}) {
			s.events.add(r.Context(), 0, "Setting for new clients changed", nil)
			writeJSON(w, ok)
		}
	})
}

// copiesPrepared remembers that the system on them has its own identity now.
func (s *Server) copiesPrepared(id int, vm string) {
	st := s.store.Get()
	if c := st.client(id); c != nil {
		c, vm = st.origin(c, vm)
		id = c.ID
	}
	open := func(k *DiskCopy) bool {
		return k.Client == id && k.VM == vm && k.State == imageReady && !k.Prepared
	}
	if slices.ContainsFunc(s.store.Get().Copies, open) {
		s.store.Update(func(st *State) error {
			for _, k := range st.Copies {
				if open(k) {
					k.Prepared = true
				}
			}
			return nil
		})
	}
}
