package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// ISOFile is one installable image on a storage.
type ISOFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// StorageLive is what the server currently knows about a storage.
type StorageLive struct {
	Online    bool      `json:"online"`
	Error     string    `json:"error,omitempty"`
	ViaServer bool      `json:"viaServer"` // ISOs are relayed over HTTP by this server
	ISOs      []ISOFile `json:"isos"`
	Total     uint64    `json:"total"`
	Free      uint64    `json:"free"`
}

// storageManager keeps every configured storage mounted read-only under Base
// and exports USB drives to the clients over NFS.
type storageManager struct {
	base string
	sys  *System
	kick chan struct{}

	mu   sync.Mutex
	live map[string]*StorageLive

	syncMu  sync.RWMutex // held for reading while a storage is looked at
	writeMu sync.Mutex
	holds   map[string]int      // how many are writing to a storage now
	writers map[string][]string // addresses of the clients whose VMs write over NFS. Guarded by mu
	paused  map[string]string   // storages that are not mounted for a while, and why
}

func newStorageManager(base string, sys *System) *storageManager {
	return &storageManager{base: base, sys: sys, kick: make(chan struct{}, 1), live: map[string]*StorageLive{}, holds: map[string]int{}, paused: map[string]string{}}
}

func (g *storageManager) Kick() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

func (g *storageManager) Live(id string) StorageLive {
	g.mu.Lock()
	defer g.mu.Unlock()
	if l := g.live[id]; l != nil {
		return *l
	}
	return StorageLive{ISOs: []ISOFile{}}
}

func (g *storageManager) Run(ctx context.Context, get func() *State) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		g.sync(get())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-g.kick:
		}
	}
}

func (g *storageManager) sync(s *State) {
	want := map[string]bool{}
	var wg sync.WaitGroup
	for _, st := range s.Storages {
		want[st.ID] = true
		wg.Add(1)
		// In parallel, so that one unreachable NAS doesn't hold up the others.
		go func() {
			defer wg.Done()
			l := g.check(st, s.Settings)
			g.mu.Lock()
			g.live[st.ID] = l
			g.mu.Unlock()
		}()
	}
	wg.Wait()
	ents, _ := os.ReadDir(g.base)
	for _, e := range ents {
		if !want[e.Name()] && !g.sys.Dev {
			dir := filepath.Join(g.base, e.Name())
			g.unexport(dir, s.Settings)
			g.sys.run("umount", "-l", dir)
			os.Remove(dir) // only succeeds on an empty, unmounted directory
		}
	}
	g.mu.Lock()
	for id := range g.live {
		if !want[id] {
			delete(g.live, id)
		}
	}
	g.mu.Unlock()
}

func (g *storageManager) unexport(dir string, c Settings) {
	for _, n := range c.networks() {
		g.sys.run("exportfs", "-u", n+":"+dir)
	}
}

// unexportAll stops sharing with a network that this server has no longer.
func (g *storageManager) unexportAll(network string) {
	ents, _ := os.ReadDir(g.base)
	for _, e := range ents {
		g.sys.run("exportfs", "-u", network+":"+filepath.Join(g.base, e.Name()))
	}
}

func (g *storageManager) check(st *Storage, c Settings) *StorageLive {
	l := &StorageLive{ISOs: []ISOFile{}, ViaServer: st.Relay}
	dir := filepath.Join(g.base, st.ID)
	fail := func(err error) *StorageLive { l.Error = err.Error(); return l }
	g.syncMu.RLock()
	defer g.syncMu.RUnlock()
	if why := g.paused[st.ID]; why != "" {
		return fail(errors.New(why))
	}
	if err := os.MkdirAll(dir, 0o755); errors.Is(err, os.ErrExist) {
		// It is mounted, but not even the folder can be looked at. The kernel
		// connects again by itself.
		return fail(errors.New("the computer with this share does not answer"))
	} else if err != nil {
		return fail(err)
	}
	if !g.sys.Dev {
		if err := g.mount(st, dir, c); err != nil {
			return fail(err)
		}
		if st.Kind == "usb" && !st.Relay {
			// Some file systems can't be shared over NFS. Relay those.
			if err := g.export(st, dir, c); err != nil {
				l.ViaServer = true
			}
		}
		l.Total, l.Free = diskSpace(dir)
	}
	isos, err := listISOs(dir)
	if err != nil {
		return fail(err)
	}
	l.Online = true
	if st.forFiles() {
		l.ISOs = isos
	}
	return l
}

func (g *storageManager) mount(st *Storage, dir string, c Settings) error {
	_, err := g.sys.run("mountpoint", "-q", dir)
	mounted := err == nil
	if st.Kind == "usb" {
		dev := "/dev/disk/by-uuid/" + st.FSUUID
		if _, err := os.Stat(dev); err != nil {
			if mounted {
				g.unexport(dir, c)
				g.sys.run("umount", "-l", dir)
			}
			return errors.New("not connected. Plug the drive in, any port will do")
		}
		if mounted {
			// A drive that was pulled and put back leaves a dead mount behind.
			if _, err := os.ReadDir(dir); err == nil && sameDevice(dir, dev) {
				if !g.held(st.ID) && mountedRW(dir) { // it was still busy when the last one had finished
					g.sys.run("mount", "-o", "remount,ro", dir)
				}
				return nil
			}
			g.unexport(dir, c)
			g.sys.run("umount", "-l", dir)
		}
		mode := "ro"
		if g.held(st.ID) {
			mode = "rw"
		}
		args := []string{"-o", mode + ",nosuid,nodev,noexec", dev, dir}
		if t, _ := g.sys.run("blkid", "-o", "value", "-s", "TYPE", dev); strings.TrimSpace(t) == "ntfs" {
			args = append([]string{"-t", "ntfs3"}, args...) // the name of this kernel's NTFS driver
		}
		_, err := g.sys.run("mount", args...)
		return err
	}
	if mounted {
		return nil
	}
	src := MountSource(st)
	return mountShare(src, dir, "ro")
}

// MountSource describes a NAS share the way both the server and clients mount it.
func MountSource(st *Storage) proto.ISOSource {
	return proto.ISOSource{Kind: st.Kind, Server: st.Server, Share: st.Share, User: st.User,
		Password: st.Password, Domain: st.Domain, Version: st.Version}
}

func mountShare(src proto.ISOSource, dir, mode string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd, cleanup, err := proto.MountCommand(ctx, src, dir, mode, true)
	if err != nil {
		return err
	}
	defer cleanup()
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s did not answer", src.Server)
		}
		return fmt.Errorf("could not connect to %s: %s", src.Server, strings.TrimSpace(string(out)))
	}
	return nil
}

func (g *storageManager) export(st *Storage, dir string, c Settings) error {
	for _, ip := range g.writersOf(st.ID) {
		if ip == "" {
			continue
		}
		if err := g.exportTo(ip, st.ID); err != nil {
			return err
		}
	}
	args := []string{"-o", "ro,no_subtree_check,insecure,all_squash,fsid=" + fsid(st.ID)}
	for _, n := range c.networks() {
		args = append(args, n+":"+dir)
	}
	_, err := g.sys.run("exportfs", args...)
	return err
}

// fsid is fixed, which keeps the clients' mounts valid when the server restarts.
func fsid(id string) string {
	sum := sha256.Sum256([]byte("orch-fsid:" + id))
	h := hex.EncodeToString(sum[:16])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// exportTo lets one client write. NFS prefers this to the rule for the whole network.
func (g *storageManager) exportTo(ip, id string) error {
	_, err := g.sys.run("exportfs", "-o", "rw,no_subtree_check,insecure,no_root_squash,fsid="+fsid(id), ip+":"+filepath.Join(g.base, id))
	return err
}

func sameDevice(dir, dev string) bool {
	out, err := exec.Command("findmnt", "-n", "-o", "SOURCE", "--mountpoint", dir).Output()
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(dev)
	return err == nil && strings.TrimSpace(string(out)) == real
}

const maxISOs = 2000

func listISOs(dir string) ([]ISOFile, error) {
	type result struct {
		l   []ISOFile
		err error
	}
	ch := make(chan result, 1)
	go func() {
		out := []ISOFile{}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == dir {
					return err
				}
				return nil // unreadable folder: skip it
			}
			rel, _ := filepath.Rel(dir, p)
			if d.IsDir() {
				if p != dir && (hidden(d.Name()) || strings.Count(rel, "/") >= 4) {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() && strings.EqualFold(path.Ext(p), ".iso") && !strings.HasPrefix(d.Name(), ".") {
				if fi, err := d.Info(); err == nil {
					out = append(out, ISOFile{Path: rel, Size: fi.Size()})
				}
				if len(out) >= maxISOs {
					return fs.SkipAll
				}
			}
			return nil
		})
		sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Path) < strings.ToLower(out[j].Path) })
		ch <- result{out, err}
	}()
	select {
	case r := <-ch:
		return r.l, r.err
	case <-time.After(20 * time.Second):
		return nil, errors.New("the storage stopped answering")
	}
}

// USBPartition is a file system the administrator can add as storage.
type USBPartition struct {
	FSUUID string `json:"fsUuid"`
	Device string `json:"device"`
	FSType string `json:"fsType"`
	Label  string `json:"label"`
	Size   uint64 `json:"size"`
	Model  string `json:"model"`
	USB    bool   `json:"usb"`
}

type lsblkDev struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Size     uint64     `json:"size"`
	Model    string     `json:"model"`
	Tran     string     `json:"tran"`
	FSType   string     `json:"fstype"`
	Label    string     `json:"label"`
	UUID     string     `json:"uuid"`
	Children []lsblkDev `json:"children"`
}

var storageFS = map[string]bool{"vfat": true, "exfat": true, "ntfs": true, "ext4": true, "ext3": true, "ext2": true, "xfs": true, "btrfs": true}

func usbPartitions() ([]USBPartition, error) {
	out, err := exec.Command("lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,TRAN,FSTYPE,LABEL,UUID").Output()
	if err != nil {
		return nil, err
	}
	return parseUSB(out)
}

func parseUSB(b []byte) ([]USBPartition, error) {
	var d struct {
		Blockdevices []lsblkDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, err
	}
	res := []USBPartition{}
	for _, disk := range d.Blockdevices {
		parts := append([]lsblkDev{disk}, disk.Children...)
		own := false
		for _, p := range parts {
			own = own || strings.HasPrefix(p.Label, "ORCH-") // our own boot and iPXE drives
		}
		if own || disk.Type != "disk" {
			continue
		}
		for _, p := range parts {
			if storageFS[p.FSType] && p.UUID != "" {
				res = append(res, USBPartition{FSUUID: p.UUID, Device: p.Name, FSType: p.FSType, Label: p.Label,
					Size: p.Size, Model: strings.TrimSpace(disk.Model), USB: disk.Tran == "usb"})
			}
		}
	}
	return res, nil
}

// freeName makes sure that no other storage has this one's name.
func (s *State) freeName(st *Storage) error {
	for _, x := range s.Storages {
		if x.ID != st.ID && strings.EqualFold(x.Name, st.Name) {
			return errors.New("another storage already has that name")
		}
	}
	return nil
}

// addStorage saves a checked storage under a new ID.
func (s *Server) addStorage(st *Storage) error {
	if st.Kind == "usb" {
		if n := s.sharedPart(s.store.Get(), func(p ServerPart) bool { return p.FSUUID == st.FSUUID }); n != "" {
			return fmt.Errorf("the folder %s on this drive is shared over the network. Stop sharing it first, and share it again afterwards", n)
		}
	}
	st.ID = "s" + randomHex(4)
	err := s.store.Update(func(x *State) error {
		if err := x.freeName(st); err != nil {
			return err
		}
		x.Storages = append(x.Storages, st)
		return nil
	})
	if err == nil {
		s.changed()
		s.storage.Kick()
	}
	return err
}

// pause keeps a drive unmounted until resume. It fails while someone writes.
func (g *storageManager) pause(id, why string) bool {
	if g.held(id) {
		return false
	}
	g.syncMu.Lock() // waits for a check that is running
	g.paused[id] = why
	g.syncMu.Unlock()
	g.mu.Lock()
	g.live[id] = &StorageLive{ISOs: []ISOFile{}, Error: why}
	g.mu.Unlock()
	return true
}

func (g *storageManager) resume(id string) {
	g.syncMu.Lock()
	delete(g.paused, id)
	g.syncMu.Unlock()
}

var fsUUIDRE = regexp.MustCompile(`^[0-9A-Za-z-]{4,64}$`)
var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

func (st *Storage) validate() error {
	st.Name = strings.TrimSpace(st.Name)
	if st.Name == "" || len(st.Name) > 60 {
		return errors.New("give the storage a name of up to 60 characters")
	}
	if strings.ContainsAny(st.Server+st.Share+st.User+st.Password+st.Domain, "\n\r\x00") {
		return errors.New("line breaks are not allowed")
	}
	if st.Use != "" && st.Use != UseFiles && st.Use != UseBackups {
		return errors.New("choose what the storage is for")
	}
	switch st.Kind {
	case "usb":
		if !fsUUIDRE.MatchString(st.FSUUID) {
			return errors.New("choose a drive")
		}
		*st = Storage{ID: st.ID, Name: st.Name, Kind: st.Kind, FSUUID: st.FSUUID, Relay: st.Relay, Use: st.Use}
	case "nfs", "cifs":
		st.FSUUID = ""
		if !hostRE.MatchString(st.Server) {
			return errors.New("the server must be a name or an IPv4 address")
		}
		if st.Kind == "nfs" {
			if !strings.HasPrefix(st.Share, "/") {
				return errors.New("an NFS export starts with /, for example /volume1/iso")
			}
			st.User, st.Password, st.Domain, st.Version = "", "", "", ""
		} else {
			st.Share = strings.Trim(strings.ReplaceAll(st.Share, `\`, "/"), "/")
			if st.Share == "" {
				return errors.New("enter the name of the Windows share")
			}
			switch st.Version {
			case "", "1.0", "2.0", "2.1", "3.0", "3.1.1":
			default:
				return errors.New("unknown SMB version")
			}
		}
	default:
		return errors.New("unknown storage type")
	}
	return nil
}

// ---- ISO access for clients ----

func isoToken(secret []byte, storage, p string) string {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(storage + "\x00" + p))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// isoSource says how a client should open an ISO.
func (g *storageManager) isoSource(s *State, ref *proto.ISORef) (*proto.ISOSource, error) {
	st := s.storage(ref.Storage)
	if st == nil {
		return nil, errors.New("the storage that holds the ISO was removed. Choose another ISO")
	}
	l := g.Live(st.ID)
	if l.ViaServer {
		if !l.Online {
			return nil, fmt.Errorf("storage %q is not available: %s", st.Name, l.Error)
		}
		return &proto.ISOSource{Kind: "http", URL: s.fileURL(st.ID, ref.Path)}, nil
	}
	if st.Kind == "usb" {
		if !l.Online {
			return nil, fmt.Errorf("storage %q is not available: %s", st.Name, l.Error)
		}
		return &proto.ISOSource{Kind: "nfs", Server: s.Settings.IP(), Share: filepath.Join(g.base, st.ID), Path: ref.Path}, nil
	}
	src := MountSource(st)
	src.Path = ref.Path
	return &src, nil
}

func (g *storageManager) serveISO(secret func() []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, p := r.PathValue("storage"), r.PathValue("path")
		if !hmac.Equal([]byte(isoToken(secret(), id, p)), []byte(r.PathValue("token"))) {
			http.NotFound(w, r)
			return
		}
		root, err := os.OpenRoot(filepath.Join(g.base, id))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer root.Close()
		f, err := root.Open(p)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", fi.ModTime(), f)
	}
}
