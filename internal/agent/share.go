package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// shareManager offers folders and whole drives of this machine to other
// computers. Folders go through Samba and the kernel's NFS server, drives through
// the kernel's iSCSI and NVMe targets or qemu-nbd. The server uses it for its own
// drives too, see owndrives.go.
type shareManager struct {
	dir    string // for its own mounts
	disks  func() []proto.Disk
	free   func(drive string) error // whether something else on this machine uses the drive
	notify func()

	// The server has files of its own on some partitions, and a Samba with other
	// shares. Both are nil on a client.
	mount func(p proto.Partition, write bool) (dir string, done func(), err error)
	samba func(ctx context.Context, sections string, guests bool, closed []string) error

	op     sync.Mutex // one change at a time
	want   []proto.Share
	on     map[string]*openShare
	vols   map[string]*shareVolume // by Partition.Path
	paused []string                // drives that a job uses now
	smbOn  string                  // the sections that Samba has now
	failed map[string]failedShare  // by Share.ID

	ctx context.Context // of the task that changes the shares now, for its commands

	mu sync.Mutex
	st []proto.ShareStatus
}

type openShare struct {
	s     proto.Share
	m     *shareManager
	dev   string // the real device of the drive
	close func()
	users func() []proto.ShareUser // of block storage
}

// failedShare is tried again after a while.
type failedShare struct {
	err error
	at  time.Time
}

const shareRetry = 30 * time.Second

// shareVolume is a partition that is mounted for one or more shares.
type shareVolume struct {
	dir   string
	write bool
	used  int
	close func()
}

func newShares(dir string, notify func()) *shareManager {
	return &shareManager{ctx: context.Background(), dir: dir, disks: disks, notify: notify, free: func(string) error { return nil }, on: map[string]*openShare{}, vols: map[string]*shareVolume{}, failed: map[string]failedShare{}}
}

const (
	shareIQN = "iqn.2026-12.lan.orch:share-"
	shareNQN = "nqn.2026-12.lan.orch:share-"
)

var (
	shareNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	shareIDRE   = regexp.MustCompile(`^h[0-9a-f]{8}$`)
	shareUserRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)
	// What the kernel and Samba take for a part of their own settings.
	shareTextRE = regexp.MustCompile(`^[\x20-\x7e]*$`)
)

func (m *shareManager) status() []proto.ShareStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.st)
}

// clearOld ends what an earlier run of this program left behind.
func (m *shareManager) clearOld() {
	m.op.Lock()
	defer m.op.Unlock()
	targets := newSAN("", nil)
	l, _ := filepath.Glob(targets.root + "/iscsi/" + shareIQN + "*")
	for _, t := range l {
		targets.remove(filepath.Base(t))
	}
	l, _ = filepath.Glob(nvmetRoot + "/subsystems/" + shareNQN + "*")
	for _, t := range l {
		removeNVMe(filepath.Base(t))
	}
	l, _ = filepath.Glob(proto.ShareDir + "/*")
	for _, d := range l {
		unexportNFS(m.ctx, d, nil)
		unmountShare(m.ctx, d)
	}
	l, _ = filepath.Glob(m.dir + "/*")
	for _, d := range l {
		unmountShare(m.ctx, d)
	}
	l, _ = filepath.Glob("/dev/mapper/share-*")
	for _, d := range l {
		name := filepath.Base(d)
		if run(m.ctx, "cryptsetup", "close", name) != nil {
			run(m.ctx, "dmsetup", "remove", name)
		}
	}
}

// apply shares exactly what is in l. What is shared already stays as it is. The
// error is about those that were not in the list before.
func (m *shareManager) apply(ctx context.Context, l []proto.Share) error {
	for _, s := range l {
		if err := checkShare(&s); err != nil {
			return err
		}
	}
	m.op.Lock()
	defer m.op.Unlock()
	defer m.forTask(ctx)()
	known := map[string]bool{}
	for _, s := range m.want {
		known[s.ID] = true
	}
	m.want = slices.Clone(l)
	clear(m.failed)
	errs := m.sync()
	for _, s := range l {
		if err := errs[s.ID]; err != nil && !known[s.ID] {
			return err
		}
	}
	return nil
}

func checkShare(s *proto.Share) error {
	bad := errors.New("the server sent a share that is not valid")
	if !shareIDRE.MatchString(s.ID) || !shareTextRE.MatchString(s.User+s.Password+s.Target) || s.User != "" && !shareUserRE.MatchString(s.User) {
		return bad
	}
	for _, a := range s.Allow {
		if _, err := allowed(a); err != nil {
			return bad
		}
	}
	if s.What == proto.ShareFiles && (!shareNameRE.MatchString(s.Name) || !filepath.IsLocal(s.Folder) && s.Folder != "" || strings.ContainsAny(s.Folder, "\r\n\x00%")) {
		return bad
	}
	return nil
}

func allowed(a string) (netip.Prefix, error) {
	if ip, err := netip.ParseAddr(a); err == nil {
		return netip.PrefixFrom(ip, ip.BitLen()), nil
	}
	return netip.ParsePrefix(a)
}

func isAllowed(l []string, addr string) bool {
	ip, err := netip.ParseAddr(addr)
	return err == nil && slices.ContainsFunc(l, func(a string) bool {
		p, err := allowed(a)
		return err == nil && p.Contains(ip.Unmap())
	})
}

// forTask takes the context of a task until the result is called. The caller holds
// op. What began is finished even if the task is canceled.
func (m *shareManager) forTask(ctx context.Context) func() {
	m.ctx = context.WithoutCancel(ctx)
	return func() { m.ctx = context.Background() }
}

// isPaused is also true for a share that arrives while the job runs, such as
// after a restart of the server.
func (m *shareManager) isPaused(drive string) bool {
	return slices.ContainsFunc(m.paused, func(p string) bool { return p == allDrives || sameDrive(p, drive) })
}

const allDrives = "*"

// sync opens and closes shares until they are as wanted. The caller holds op.
func (m *shareManager) sync() map[string]error {
	errs := map[string]error{}
	states := map[string]string{}
	writes := map[string]bool{} // partitions that a share writes to
	for _, s := range m.want {
		writes[s.Partition] = writes[s.Partition] || s.Write
	}
	wanted := func(o *openShare) bool {
		if dev, err := filepath.EvalSymlinks(o.s.Drive); err != nil || dev != o.dev || m.isPaused(o.s.Drive) {
			return false
		}
		if v := m.vols[o.s.Partition]; v != nil && v.write != writes[o.s.Partition] {
			return false
		}
		return slices.ContainsFunc(m.want, func(s proto.Share) bool { return reflect.DeepEqual(s, o.s) })
	}
	var closed []string
	var end []*openShare
	for id, o := range m.on {
		if !wanted(o) {
			if o.s.SMB {
				closed = append(closed, o.s.Name)
			}
			end = append(end, o)
			delete(m.on, id)
		}
	}
	if len(closed) > 0 { // before the folders go
		if err := m.syncSamba(closed); err != nil {
			log.Print("samba: ", err)
		}
	}
	for _, o := range end {
		o.close()
	}
	var all []proto.Disk
	opened := false
	for _, s := range m.want {
		if m.on[s.ID] != nil {
			continue
		}
		if f, ok := m.failed[s.ID]; ok && time.Since(f.at) < shareRetry && !m.isPaused(s.Drive) {
			errs[s.ID] = f.err
			continue
		}
		delete(m.failed, s.ID)
		if all == nil {
			all = m.disks()
		}
		i := slices.IndexFunc(all, func(d proto.Disk) bool { return d.Path == s.Drive })
		switch {
		case m.isPaused(s.Drive):
			states[s.ID] = proto.SharePaused
			continue
		case i < 0:
			states[s.ID] = proto.ShareWaiting
			errs[s.ID] = errors.New("the drive is not plugged in")
			continue
		}
		o, err := m.open(s, all[i], writes[s.Partition])
		if err != nil {
			errs[s.ID], m.failed[s.ID] = err, failedShare{err, time.Now()}
			continue
		}
		m.on[s.ID], opened = o, opened || s.SMB
	}
	if opened {
		if err := m.syncSamba(nil); err != nil {
			for id, o := range m.on {
				if o.s.SMB {
					errs[id] = fmt.Errorf("the Windows share could not be started: %w", err)
				}
			}
		}
	}
	var st []proto.ShareStatus
	users := m.users()
	for _, s := range m.want {
		x := proto.ShareStatus{ID: s.ID, State: proto.ShareOn, Users: users[s.ID]}
		if err := errs[s.ID]; err != nil {
			x.State, x.Error = proto.ShareFailed, err.Error()
		}
		if v := states[s.ID]; v != "" {
			x.State = v
		}
		if x.Users == nil {
			x.Users = []proto.ShareUser{}
		}
		st = append(st, x)
	}
	m.mu.Lock()
	changed := !reflect.DeepEqual(m.st, st)
	m.st = st
	m.mu.Unlock()
	if changed && m.notify != nil {
		m.notify()
	}
	return errs
}

// loop notices drives that come and go, and who is connected.
func (m *shareManager) loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		m.op.Lock()
		if len(m.want)+len(m.on) > 0 {
			m.sync()
		}
		m.op.Unlock()
	}
}

// hold takes the shares of these drives off the network, for a job that needs the
// drives to itself. It refuses while somebody is connected. The result brings
// them back.
func (m *shareManager) hold(ctx context.Context, drives []string) (func(), error) {
	m.op.Lock()
	defer m.op.Unlock()
	defer m.forTask(ctx)()
	var mine []string // as the shares name them. A partition stands for its drive
	for _, s := range m.want {
		if !slices.Contains(mine, s.Drive) && (len(drives) == 0 || slices.ContainsFunc(drives, func(d string) bool { return sameDrive(d, s.Drive) })) {
			mine = append(mine, s.Drive)
		}
	}
	if len(mine) > 0 {
		m.sync()
	}
	for _, st := range m.status() {
		i := slices.IndexFunc(m.want, func(s proto.Share) bool { return s.ID == st.ID })
		if i >= 0 && slices.Contains(mine, m.want[i].Drive) && len(st.Users) > 0 {
			u := st.Users[0]
			who := u.Name
			if who == "" {
				who = u.Address
			}
			return nil, fmt.Errorf("the drive is shared, and %s is connected to it. Stop sharing first", who)
		}
	}
	if drives = slices.Clone(drives); len(drives) == 0 {
		drives = []string{allDrives}
	}
	m.paused = append(m.paused, drives...)
	if len(mine) > 0 {
		m.sync()
	}
	return func() {
		m.op.Lock()
		defer m.op.Unlock()
		defer m.forTask(ctx)()
		for _, d := range drives {
			if i := slices.Index(m.paused, d); i >= 0 {
				m.paused = slices.Delete(m.paused, i, i+1)
			}
		}
		if len(m.want)+len(m.on) > 0 {
			m.sync()
		}
	}, nil
}

// uses says why a VM can't have a drive.
func (m *shareManager) uses(path string) error {
	m.op.Lock()
	defer m.op.Unlock()
	for _, s := range m.want {
		if sameDrive(s.Drive, path) {
			return fmt.Errorf("the drive %s is shared over the network. Stop sharing it first", filepath.Base(wholeDrive(path)))
		}
	}
	return nil
}

func (m *shareManager) drives() []string {
	m.op.Lock()
	defer m.op.Unlock()
	var l []string
	for _, s := range m.want {
		l = append(l, s.Drive)
	}
	return l
}

func (m *shareManager) open(s proto.Share, d proto.Disk, write bool) (*openShare, error) {
	if d.BootDrive {
		return nil, errors.New("this machine started from that drive")
	}
	if err := m.free(s.Drive); err != nil {
		return nil, err
	}
	dev, err := filepath.EvalSymlinks(s.Drive)
	if err != nil {
		return nil, errors.New("the drive is not plugged in")
	}
	o := &openShare{s: s, m: m, dev: dev}
	if s.What == proto.ShareFiles {
		o.close, err = m.openFiles(s, d, write)
		return o, err
	}
	if err := checkFree(m.ctx, s.Drive); err != nil {
		return nil, err
	}
	switch s.Via {
	case proto.SANiSCSI:
		err = o.openISCSI(d)
	case proto.SANNVMe:
		err = o.openNVMe()
	case proto.ShareNBD:
		err = o.openNBD(m.dir)
	default:
		err = errors.New("the kind of share is not known")
	}
	return o, err
}

// ---- files ----

func (m *shareManager) openFiles(s proto.Share, d proto.Disk, write bool) (done func(), err error) {
	i := slices.IndexFunc(d.Partitions, func(p proto.Partition) bool { return p.Path == s.Partition })
	if i < 0 {
		return nil, errors.New("the partition is not on the drive any more")
	}
	v := m.vols[s.Partition]
	if v == nil {
		if v, err = m.openVolume(d.Partitions[i], s.Keys, write); err != nil {
			return nil, err
		}
		m.vols[s.Partition] = v
	}
	v.used++
	release := func() {
		if v.used--; v.used == 0 {
			delete(m.vols, s.Partition)
			v.close()
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	// A link in the folder's path must not lead out of the partition.
	src, err := filepath.EvalSymlinks(filepath.Join(v.dir, s.Folder))
	if fi, e := os.Stat(src); err != nil || e != nil || !fi.IsDir() || src != v.dir && !strings.HasPrefix(src, v.dir+"/") {
		return nil, fmt.Errorf("the folder %s is not on the drive", s.Folder)
	}
	dir := filepath.Join(proto.ShareDir, s.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := run(m.ctx, "mount", "--bind", "--", src, dir); err != nil {
		os.Remove(dir)
		return nil, err
	}
	if s.NFS {
		if err := exportNFS(m.ctx, &s, dir); err != nil {
			unexportNFS(m.ctx, dir, s.Allow)
			unmountShare(m.ctx, dir)
			return nil, err
		}
	}
	return func() {
		if s.NFS {
			unexportNFS(m.ctx, dir, s.Allow)
		}
		unmountShare(m.ctx, dir)
		release()
	}, nil
}

func unmountShare(ctx context.Context, dir string) {
	for range 20 { // the kernel needs a moment after the last connection ended
		if !isMounted(dir) || run(ctx, "umount", dir) == nil {
			os.Remove(dir)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	run(ctx, "umount", "-l", dir)
	os.Remove(dir)
}

// openVolume mounts a partition. Only to read, it goes through a loop device that
// is read-only, so that not even the kernel can change the drive.
func (m *shareManager) openVolume(p proto.Partition, keys []string, write bool) (v *shareVolume, err error) {
	if m.mount != nil {
		dir, done, err := m.mount(p, write)
		if err != nil {
			return nil, err
		}
		if dir != "" {
			return &shareVolume{dir: dir, write: write, close: done}, nil
		}
	}
	if err := checkFree(m.ctx, p.Path); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(m.ctx, time.Minute)
	defer cancel()
	var undo []func()
	closeAll := func() {
		for _, f := range slices.Backward(undo) {
			f()
		}
	}
	defer func() {
		if err != nil {
			closeAll()
		}
	}()
	dev, err := filepath.EvalSymlinks(p.Path)
	if err != nil {
		return nil, errors.New("the partition is not there any more")
	}
	name := "share-" + filepath.Base(dev)
	if !write {
		b, err := trace.Command(ctx, "losetup", "--read-only", "--find", "--show", "--", dev).Output()
		if dev = strings.TrimSpace(string(b)); err != nil || dev == "" {
			return nil, errors.New("the partition can't be opened")
		}
		undo = append(undo, func() { run(m.ctx, "losetup", "-d", dev) })
	}
	kind := p.FSType
	if kind == "BitLocker" {
		if readBitLocker(dev).ClearKey {
			keys = append([]string{"none"}, keys...)
		}
		if !unlockVolume(ctx, dev, name, keys, write) {
			return nil, errLocked
		}
		undo = append(undo, func() { run(m.ctx, "cryptsetup", "close", name) })
		dev, kind = "/dev/mapper/"+name, "ntfs"
	}
	opts, known := mountTypes[kind]
	if !known {
		if kind == "" {
			kind = "on this partition"
		}
		return nil, fmt.Errorf("the file system %s can't be shared as files. Share the whole drive instead", kind)
	}
	o := opts[0]
	if write {
		o = opts[1]
	}
	dir := filepath.Join(m.dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o += ",nosuid,nodev,noexec,noatime"
	if kind == "ntfs" {
		// The kernel's driver, because only that works with NFS. It doesn't ask
		// whether a Windows is only hibernated.
		if write && run(ctx, "ntfs-3g.probe", "--readwrite", dev) != nil {
			return nil, errors.New("it can only be read. If it holds Windows, restart Windows once, because Shut down keeps its drive reserved (fast startup)")
		}
		err = run(ctx, "mount", "-i", "-t", "ntfs", "-o", o, "--", dev, dir)
		if err != nil {
			err = run(ctx, "mount", "-i", "-t", "ntfs3", "-o", o, "--", dev, dir)
		}
	} else {
		err = run(ctx, "mount", "-t", kind, "-o", o, "--", dev, dir)
	}
	if err != nil {
		log.Print("share: ", err)
		os.Remove(dir)
		return nil, errors.New("its file system is damaged or still in use by a system that was not shut down fully")
	}
	undo = append(undo, func() { unmountShare(m.ctx, dir) })
	var st unix.Statfs_t
	if write && (unix.Statfs(dir, &st) != nil || st.Flags&unix.ST_RDONLY != 0) {
		return nil, errors.New("it can only be read, because its file system has errors")
	}
	return &shareVolume{dir: dir, write: write, close: closeAll}, nil
}

// ---- NFS ----

func exportNFS(ctx context.Context, s *proto.Share, dir string) error {
	if err := run(ctx, "systemctl", "start", "nfs-server"); err != nil {
		return fmt.Errorf("the NFS server could not be started: %w", err)
	}
	mode := "ro"
	if s.Write {
		mode = "rw"
	}
	for _, a := range s.Allow {
		// Everybody is root on the drive, because its owners are those of another system.
		err := run(ctx, "exportfs", "-o", mode+",no_subtree_check,insecure,all_squash,anonuid=0,anongid=0,fsid="+shareFSID(s.ID), a+":"+dir)
		if err != nil {
			if strings.Contains(err.Error(), "does not support NFS export") {
				return errors.New("the file system of this partition can't be shared over NFS. Use the Windows share only")
			}
			return fmt.Errorf("the folder could not be shared over NFS: %w", err)
		}
	}
	return nil
}

// shareFSID stays the same after a restart, so that other computers don't lose the folder.
func shareFSID(id string) string { return "0c5a4e00-0000-4000-8000-0000" + strings.TrimPrefix(id, "h") }

func unexportNFS(ctx context.Context, dir string, allow []string) {
	if allow == nil { // whoever it was
		out, _ := exec.Command("exportfs", "-s").Output()
		for l := range strings.Lines(string(out)) {
			if f := strings.Fields(l); len(f) > 1 && f[0] == dir {
				h, _, _ := strings.Cut(f[1], "(")
				allow = append(allow, h)
			}
		}
		if len(allow) == 0 {
			return
		}
	}
	for _, a := range allow {
		run(ctx, "exportfs", "-u", a+":"+dir)
	}
	run(ctx, "exportfs", "-f")
	os.WriteFile("/proc/fs/nfsd/unlock_filesystem", []byte(dir), 0o600) // whoever still has a file open loses it
}

// ---- Samba ----

// smbSections describes the folders for Samba.
func smbSections(l []proto.Share) (text string, guests bool) {
	var b strings.Builder
	for _, s := range l {
		ro, who := "yes", "\tvalid users = "+smbAccount(s.User)
		if s.Write {
			ro = "no"
		}
		if s.User == "" {
			guests, who = true, "\tguest ok = yes\n\tguest only = yes"
		}
		fmt.Fprintf(&b, "\n[%s]\n\tpath = %s\n\tread only = %s\n%s\n\tforce user = root\n\tcreate mask = 0666\n\tdirectory mask = 0777\n", s.Name, filepath.Join(proto.ShareDir, s.Name), ro, who)
	}
	return b.String(), guests
}

// smbAccount is the system's account behind a user name, so that nobody gets to
// name one that exists already.
func smbAccount(user string) string { return "share-" + user }

const smbUserMap = "/etc/samba/orch-share-users"

// SMBGlobals are the settings for Samba that the shares need besides their own.
func SMBGlobals(guests bool) string {
	g := "never"
	if guests {
		g = "bad user"
	}
	return "\tusername map = " + smbUserMap + "\n\tmap to guest = " + g + "\n\tguest account = nobody\n"
}

func (m *shareManager) syncSamba(closed []string) error {
	var l []proto.Share
	for _, s := range m.want {
		if o := m.on[s.ID]; o != nil && o.s.SMB {
			l = append(l, o.s)
		}
	}
	text, guests := smbSections(l)
	key := text
	for _, s := range l {
		key += s.User + "\x00" + s.Password + "\n"
	}
	if key == m.smbOn && len(closed) == 0 {
		return nil
	}
	if err := smbAccounts(m.ctx, l); err != nil {
		return err
	}
	apply := clientSamba
	if m.samba != nil {
		apply = m.samba
	}
	if err := apply(m.ctx, text, guests, closed); err != nil {
		return err
	}
	m.smbOn = key
	return nil
}

// smbAccounts makes the accounts that the shares need.
func smbAccounts(ctx context.Context, l []proto.Share) error {
	users, text := map[string]string{}, ""
	for _, s := range l {
		if s.User != "" && users[s.User] == "" {
			users[s.User] = s.Password
			text += smbAccount(s.User) + " = " + s.User + "\n"
		}
	}
	if err := os.WriteFile(smbUserMap, []byte(text), 0o644); err != nil {
		return err
	}
	for u, pw := range users {
		a := smbAccount(u)
		if exec.Command("id", "-u", a).Run() != nil {
			if err := run(ctx, "useradd", "--system", "--no-create-home", "--shell", "/usr/sbin/nologin", a); err != nil {
				return err
			}
		}
		cmd := trace.Command(trace.Hide(ctx, pw), "smbpasswd", "-s", "-a", a)
		cmd.Stdin = strings.NewReader(pw + "\n" + pw + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("smbpasswd: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func clientSamba(ctx context.Context, sections string, guests bool, closed []string) error {
	conf := `# Written by the agent of the orchestration server.
[global]
	server role = standalone server
	disable netbios = yes
	smb ports = 445
	server min protocol = SMB3
	load printers = no
	printing = bsd
	printcap name = /dev/null
	disable spoolss = yes
	log level = 0
` + SMBGlobals(guests) + sections
	if err := os.WriteFile("/etc/samba/smb.conf", []byte(conf), 0o644); err != nil {
		return err
	}
	if sections == "" {
		return run(ctx, "systemctl", "stop", "smbd")
	}
	if exec.Command("systemctl", "is-active", "--quiet", "smbd").Run() != nil {
		return run(ctx, "systemctl", "restart", "smbd")
	}
	run(ctx, "smbcontrol", "smbd", "reload-config")
	for _, n := range closed {
		run(ctx, "smbcontrol", "smbd", "close-share", n)
	}
	return nil
}

// ---- whole drives ----

// openISCSI uses the same target as a client that boots as iSCSI storage.
func (o *openShare) openISCSI(d proto.Disk) error {
	m := newSAN("", nil)
	os.MkdirAll("/etc/target", 0o700)
	for _, x := range []string{"target_core_iblock", "iscsi_target_mod"} {
		if err := run(o.m.ctx, "modprobe", x); err != nil {
			return fmt.Errorf("could not load the iSCSI target: %w", err)
		}
	}
	if err := mkdir(m.root + "/iscsi"); err != nil {
		return err
	}
	c := &proto.SANConfig{ReadOnly: !o.s.Write, User: o.s.User, Password: o.s.Password}
	t := proto.SANTarget{IQN: o.s.Target, Disk: o.s.Drive, Name: d.Model}
	n, _ := strconv.ParseUint(strings.TrimPrefix(o.s.ID, "h"), 16, 32)
	if err := m.export(o.m.ctx, c, 1000+int(n%1e6), t); err != nil {
		m.remove(t.IQN)
		return err
	}
	o.close = func() { m.remove(t.IQN) }
	o.users = func() []proto.ShareUser {
		tpg := m.iscsi(t.IQN) + "/tpgt_1"
		l := []proto.ShareUser{}
		names := sessions(tpg)
		ips := peersOf(3260)
		for i, n := range names {
			u := proto.ShareUser{Name: n, Via: proto.SANiSCSI}
			if len(ips) == len(names) && len(names) == 1 {
				u.Address = ips[i]
			}
			l = append(l, u)
		}
		if o.s.Write { // two computers that write would destroy the files
			oneAtATime(tpg, len(names) > 0)
		}
		return l
	}
	return nil
}

const nvmetRoot = "/sys/kernel/config/nvmet"

func (o *openShare) openNVMe() (err error) {
	for _, x := range []string{"nvmet", "nvmet-tcp"} {
		if err := run(o.m.ctx, "modprobe", x); err != nil {
			return fmt.Errorf("could not load the NVMe target: %w", err)
		}
	}
	nqn, dev := o.s.Target, o.dev
	guard := "share-ro-" + o.s.ID
	o.close = func() {
		removeNVMe(nqn)
		if !o.s.Write {
			run(o.m.ctx, "dmsetup", "remove", "--retry", guard)
		}
	}
	defer func() {
		if err != nil {
			o.close()
		}
	}()
	if !o.s.Write {
		// The target has no switch for that, and opens its device for writing. This
		// device answers every write with an error.
		if err := run(o.m.ctx, "modprobe", "dm-flakey"); err != nil {
			return err
		}
		size := strings.TrimSpace(readFile("/sys/class/block/" + filepath.Base(dev) + "/size"))
		table := fmt.Sprintf("0 %s flakey %s 0 0 1 1 error_writes", size, dev)
		if err := run(o.m.ctx, "dmsetup", "create", guard, "--table", table); err != nil {
			return err
		}
		dev = "/dev/mapper/" + guard
	}
	sub, port := nvmetRoot+"/subsystems/"+nqn, nvmetRoot+"/ports/"+strconv.Itoa(o.s.Port)
	ns, host := sub+"/namespaces/1", nvmetRoot+"/hosts/"+hostNQN(nqn)
	set := func(l ...string) error {
		for i := 0; i < len(l); i += 2 {
			if err := os.WriteFile(l[i], []byte(l[i+1]), 0o644); err != nil {
				return fmt.Errorf("could not share the drive over NVMe: %w", err)
			}
		}
		return nil
	}
	for _, d := range []string{sub, ns} {
		if err := mkdir(d); err != nil {
			return err
		}
	}
	id := o.s.ID[1:]
	open := "1"
	if o.s.User != "" {
		open = "0"
	}
	if err := set(sub+"/attr_allow_any_host", open, sub+"/attr_serial", "orch"+id, ns+"/device_path", dev,
		ns+"/device_uuid", shareFSID(o.s.ID), ns+"/enable", "1"); err != nil {
		return err
	}
	if o.s.User != "" {
		if err := mkdir(host); err != nil {
			return err
		}
		if err := set(host+"/dhchap_key", o.s.Password); err != nil {
			return err
		}
		if err := os.Symlink(host, sub+"/allowed_hosts/"+hostNQN(nqn)); err != nil && !os.IsExist(err) {
			return err
		}
	}
	if err := mkdir(port); err != nil {
		return err
	}
	if err := set(port+"/addr_trtype", "tcp", port+"/addr_adrfam", "ipv4", port+"/addr_traddr", "0.0.0.0", port+"/addr_trsvcid", strconv.Itoa(o.s.Port)); err != nil {
		return err
	}
	if err := os.Symlink(sub, port+"/subsystems/"+nqn); err != nil && !os.IsExist(err) {
		return fmt.Errorf("could not share the drive over NVMe: %w", err)
	}
	o.users = func() []proto.ShareUser { return addresses(peersOf(o.s.Port), proto.SANNVMe) }
	return nil
}

// hostNQN is the name that a computer has to give for a share with a password.
func hostNQN(nqn string) string { return nqn + ":host" }

func removeNVMe(nqn string) {
	ports, _ := filepath.Glob(nvmetRoot + "/ports/*/subsystems/" + nqn)
	for _, p := range ports {
		os.Remove(p)
		os.Remove(filepath.Dir(filepath.Dir(p)))
	}
	sub := nvmetRoot + "/subsystems/" + nqn
	os.Remove(sub + "/allowed_hosts/" + hostNQN(nqn))
	os.Remove(nvmetRoot + "/hosts/" + hostNQN(nqn))
	os.WriteFile(sub+"/namespaces/1/enable", []byte("0"), 0o644)
	os.Remove(sub + "/namespaces/1")
	os.Remove(sub)
}

// openNBD runs qemu-nbd on a socket of its own, and lets only the allowed
// computers through to it. NBD itself has no password.
func (o *openShare) openNBD(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sock := filepath.Join(dir, o.s.ID+".sock")
	os.Remove(sock)
	args := []string{"--socket", sock, "--persistent", "--shared=0", "--format=raw", "--cache=none", "--export-name", o.s.Target}
	if !o.s.Write {
		args = append(args, "--read-only")
	} else {
		args = append(args, "--discard=unmap")
	}
	cmd := trace.Plain(o.m.ctx, "qemu-nbd", append(args, "--", o.dev)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out tail
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		return err
	}
	go func() { defer r.Close(); splitLines(r, func(l string) { out.add(l, false) }) }()
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	stop := func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-exited
		}
		os.Remove(sock)
	}
	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		select {
		case <-exited:
			return fmt.Errorf("the drive could not be shared over NBD: %s", out.last())
		case <-time.After(100 * time.Millisecond):
		}
		if i > 100 {
			stop()
			return errors.New("the drive could not be shared over NBD in time")
		}
	}
	l, err := net.Listen("tcp4", ":"+strconv.Itoa(o.s.Port))
	if err != nil {
		stop()
		return err
	}
	var mu sync.Mutex
	conns := map[net.Conn]string{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			ip, _, _ := net.SplitHostPort(c.RemoteAddr().String())
			mu.Lock()
			other := false
			for _, x := range conns {
				other = other || x != ip
			}
			ok := isAllowed(o.s.Allow, ip) && !(o.s.Write && other)
			if ok {
				conns[c] = ip
			}
			mu.Unlock()
			if !ok {
				c.Close()
				continue
			}
			go func() {
				defer func() { mu.Lock(); delete(conns, c); mu.Unlock() }()
				defer c.Close()
				b, err := net.Dial("unix", sock)
				if err != nil {
					return
				}
				defer b.Close()
				go func() { io.Copy(b, c); b.Close() }()
				io.Copy(c, b)
			}()
		}
	}()
	o.close = func() {
		l.Close()
		mu.Lock()
		for c := range conns {
			c.Close()
		}
		mu.Unlock()
		stop()
	}
	o.users = func() []proto.ShareUser {
		mu.Lock()
		defer mu.Unlock()
		var l []string
		for _, ip := range conns {
			l = appendNew(l, ip)
		}
		slices.Sort(l)
		return addresses(l, proto.ShareNBD)
	}
	return nil
}

// ---- who is connected ----

func addresses(ips []string, via string) []proto.ShareUser {
	l := []proto.ShareUser{}
	for _, ip := range ips {
		l = append(l, proto.ShareUser{Address: ip, Via: via})
	}
	return l
}

func (m *shareManager) users() map[string][]proto.ShareUser {
	out := map[string][]proto.ShareUser{}
	smb, nfs := false, false
	for id, o := range m.on {
		if o.users != nil {
			out[id] = o.users()
		}
		smb, nfs = smb || o.s.SMB, nfs || o.s.NFS
	}
	var names map[string][]proto.ShareUser
	if smb {
		b, _ := exec.Command("smbstatus", "--json").Output()
		names = smbUsers(b)
	}
	var ips []string
	if nfs {
		ips = peersOf(2049)
	}
	for id, o := range m.on {
		if o.s.SMB {
			out[id] = append(out[id], names[strings.ToLower(o.s.Name)]...)
		}
		if o.s.NFS {
			for _, ip := range ips {
				// The server's own clients are connected to it for other reasons.
				if isAllowed(o.s.Allow, ip) && m.samba == nil {
					out[id] = append(out[id], proto.ShareUser{Address: ip, Via: "nfs"})
				}
			}
		}
	}
	return out
}

// smbUsers reads the output of smbstatus: who uses which share.
func smbUsers(b []byte) map[string][]proto.ShareUser {
	var in struct {
		Sessions map[string]struct {
			Machine string `json:"remote_machine"`
			Host    string `json:"hostname"`
		} `json:"sessions"`
		Tcons map[string]struct {
			Service string `json:"service"`
			Session string `json:"session_id"`
			Machine string `json:"machine"`
		} `json:"tcons"`
	}
	out := map[string][]proto.ShareUser{}
	if json.Unmarshal(b, &in) != nil {
		return out
	}
	for _, t := range in.Tcons {
		u := proto.ShareUser{Name: t.Machine, Via: "smb"}
		if s, ok := in.Sessions[t.Session]; ok {
			if s.Machine != "" {
				u.Name = s.Machine
			}
			// ipv4:10.77.0.5:51022
			if f := strings.Split(s.Host, ":"); len(f) > 1 {
				u.Address = f[1]
			}
		}
		if _, err := netip.ParseAddr(u.Name); err == nil {
			u.Address, u.Name = u.Name, ""
		}
		k := strings.ToLower(t.Service)
		if !slices.Contains(out[k], u) {
			out[k] = append(out[k], u)
		}
	}
	for _, l := range out {
		slices.SortFunc(l, func(a, b proto.ShareUser) int { return strings.Compare(a.Address+a.Name, b.Address+b.Name) })
	}
	return out
}
