package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// vmDisk is a disk of the VM that is ready for QEMU.
type vmDisk struct {
	proto.VMDisk
	node   obj      // of the block device, nil for an empty CD/DVD drive
	args   []string // what QEMU needs besides, such as a password
	remote bool     // the connection to it can drop
}

// How long a disk on the network may stay silent before the VM is halted. It
// goes on by itself when the disk is back, see resumeDisks.
const diskTimeout = 30 // seconds

// lendRetry is shorter, because it only begins once the connection has ended. See tcp_retries2 in sysctl.d.
const lendRetry = 10

func (v *vmManager) mountDir() string { return v.file("mnt") }

// openDisks makes all disks of a VM ready. cleanup undoes it, also after a failure.
func (v *vmManager) openDisks(ctx context.Context, disks []proto.VMDisk, src map[string]*proto.DiskSource) ([]vmDisk, error) {
	// A share or file system that holds several files is mounted once, writable if one of them is.
	rw := map[string]bool{}
	for _, d := range disks {
		if s := src[d.ID]; s != nil && !s.ReadOnly {
			rw[mountKey(s)] = true
		}
	}
	var out []vmDisk
	for _, d := range disks {
		if d.Kind == proto.DiskDrive || d.Empty() {
			continue
		}
		s := src[d.ID]
		if s == nil {
			return nil, fmt.Errorf("the server did not say where the disk %s is", d.ID)
		}
		if k := mountKey(s); k != "" {
			if _, err := v.mount(ctx, s, rw[k]); err != nil {
				return nil, err
			}
		}
	}
	for _, d := range disks {
		x, err := v.openDisk(ctx, d, src[d.ID])
		if err != nil {
			if s := src[d.ID]; s != nil {
				err = fmt.Errorf("%s: %w", s.Label, err)
			}
			return nil, err
		}
		out = append(out, *x)
	}
	return out, nil
}

func mountKey(s *proto.DiskSource) string {
	switch {
	case s.Device != "":
		return s.Device
	case s.Share != nil && s.Share.Kind != "http":
		return s.Share.Kind + "://" + s.Share.Server + "/" + s.Share.Share
	}
	return ""
}

func mountName(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))[:12] }

// mount returns where a share or file system is mounted, and mounts it first if needed.
func (v *vmManager) mount(ctx context.Context, s *proto.DiskSource, write bool) (string, error) {
	if s.Local != "" {
		return s.Local, nil
	}
	dir := filepath.Join(v.mountDir(), mountName(mountKey(s)))
	mode := "ro"
	if write {
		mode = "rw"
	}
	if isMounted(dir) {
		if write && !mountedWritable(dir) {
			return "", errors.New("it is mounted only for reading. Shut the VM down and start it again")
		}
		return dir, nil
	}
	if s.Device != "" {
		// The VM and several containers can have files on the same drive.
		if old := ownMount(s.Device); old != "" {
			if write && !mountedWritable(old) {
				return "", errors.New("the drive is in use on this client, only for reading")
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return "", err
			}
			return dir, run(ctx, "mount", "--bind", old, dir)
		}
		if err := checkFree(ctx, s.Device); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if s.Device != "" {
		if err := mountDevice(ctx, s.Device, dir, mode); err != nil {
			os.Remove(dir)
			return "", fmt.Errorf("the client could not open its drive with the file. If Windows used it last, shut that down fully first: %w", err)
		}
		return dir, nil
	}
	nfsIdentity(ctx, v.identity)
	mctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	mount := proto.MountDisks
	if v.containers {
		mount = proto.MountContainers
	}
	cmd, done, err := mount(mctx, *s.Share, dir, mode)
	if err != nil {
		return "", err
	}
	defer done()
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(dir)
		if mctx.Err() != nil {
			return "", fmt.Errorf("the client can't reach %s. If it is outside the client network, turn on \"Relay through this server\" for the storage", s.Share.Server)
		}
		return "", fmt.Errorf("the client could not open the share on %s: %s", s.Share.Server, strings.TrimSpace(string(out)))
	}
	return dir, nil
}

// ownMount tells where the VM or a container of this client has mounted a file system.
func ownMount(device string) string {
	real, err := filepath.EvalSymlinks(device)
	if err != nil {
		return ""
	}
	out, _ := exec.Command("findmnt", "-n", "-r", "-o", "TARGET", "--source", real).Output()
	for _, d := range strings.Fields(string(out)) {
		if filepath.Base(filepath.Dir(d)) == "mnt" && strings.HasPrefix(d, "/run/orch") {
			return d
		}
	}
	return ""
}

func mountedWritable(dir string) bool {
	out, _ := exec.Command("findmnt", "-n", "-o", "OPTIONS", "--mountpoint", dir).Output()
	return strings.HasPrefix(string(out), "rw")
}

// nfsIdentity gives this client a name of its own towards NFS servers. Without
// it all clients have the same, as they run the same image, and a server would
// drop the open files of one when the next connects.
func nfsIdentity(ctx context.Context, id string) {
	if id == "" {
		return
	}
	trace.Plain(ctx, "modprobe", "nfs").Run()
	trace.Plain(ctx, "modprobe", "nfsv4").Run()
	const f = "/sys/fs/nfs/net/nfs_client/identifier"
	if readFile(f) != id {
		if err := os.WriteFile(f, []byte(id), 0o644); err != nil {
			log.Print("nfs: ", err)
		}
	}
}

func (v *vmManager) openDisk(ctx context.Context, d proto.VMDisk, s *proto.DiskSource) (*vmDisk, error) {
	x := &vmDisk{VMDisk: d}
	if d.Empty() {
		return x, nil
	}
	if d.Kind == proto.DiskDrive {
		if err := checkFree(ctx, d.Path); err != nil {
			return nil, err
		}
		x.node = rawNode(d.Node(), hostDevice(d.Path))
		return x, nil
	}
	if s == nil {
		return nil, errors.New("the server did not say where this disk is")
	}
	ro := s.ReadOnly || d.CDROM
	switch {
	case s.SAN != nil:
		x.remote = true
		file, args, err := v.openSAN(ctx, d.ID, s.SAN)
		if err != nil {
			return nil, err
		}
		x.args = args
		x.node = rawNode(d.Node(), file)
	case s.NBD != nil:
		x.remote = true
		creds, err := v.lendKey(d.ID, "client", s.NBD.Key)
		if err != nil {
			return nil, err
		}
		x.args = []string{"-object", jsonArg(creds)}
		x.node = obj{"driver": "raw", "node-name": d.Node(), "read-only": ro, "file": obj{"driver": "nbd", "export": lendExport, "read-only": ro,
			"server":    obj{"type": "inet", "host": s.NBD.Host, "port": strconv.Itoa(s.NBD.Port)},
			"tls-creds": creds["id"], "tls-hostname": proto.LendUser, "reconnect-delay": lendRetry}}
		if !ro {
			file := x.node["file"].(obj)
			x.node["discard"], file["discard"] = "unmap", "unmap"
			x.node["cache"], file["cache"] = obj{"direct": true}, obj{"direct": true}
		}
	case s.Own != "":
		x.node = fileNode(d.Node(), cmp.Or(s.Format, "raw"), s.Own, ro)
	case s.Share != nil && s.Share.Kind == "http":
		x.remote = true
		x.node = obj{"driver": "raw", "node-name": d.Node(), "read-only": true,
			"file": obj{"driver": "http", "url": s.Share.URL, "readahead": 1 << 20, "timeout": diskTimeout, "read-only": true}}
	default:
		x.remote = s.Share != nil
		dir, err := v.mount(ctx, s, !ro)
		if err != nil {
			return nil, err
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		p := filepath.Join(dir, s.File)
		fi, err := root.Stat(s.File)
		if errors.Is(err, os.ErrNotExist) && s.Create > 0 && !ro && (s.Device != "" || s.Local != "") {
			if err = makeDiskFile(ctx, p, s.Format, s.Create); err != nil {
				return nil, err
			}
			fi, err = root.Stat(s.File)
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("the file is not there any more")
		}
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			return nil, errors.New("this is not a file")
		}
		f := s.Format
		if d.CDROM || f == "" {
			f = "raw"
		}
		x.node = fileNode(d.Node(), f, p, ro)
	}
	return x, nil
}

func hostDevice(path string) obj {
	return obj{"driver": "host_device", "filename": path, "cache": obj{"direct": true}, "discard": "unmap"}
}

func rawNode(name string, file obj) obj {
	return obj{"driver": "raw", "node-name": name, "discard": "unmap", "cache": obj{"direct": true}, "file": file}
}

func fileNode(name, format, path string, ro bool) obj {
	n := obj{"driver": format, "node-name": name, "read-only": ro}
	f := obj{"driver": "file", "filename": path, "read-only": ro}
	if !ro {
		n["discard"], f["discard"] = "unmap", "unmap"
		n["cache"], f["cache"] = obj{"direct": true}, obj{"direct": true}
	}
	n["file"] = f
	return n
}

// diskArgs are QEMU's arguments for the disks. They start in the order of the list.
func diskArgs(disks []vmDisk) []string {
	var a []string
	ports := newPorts()
	taken := make([]string, len(disks))
	// A hard disk keeps the port it had in older versions, and so does a CD/DVD drive.
	for i, d := range disks {
		if !d.CDROM && d.Bus != "virtio" && d.Bus != "nvme" {
			taken[i] = ports.next(false)
		}
	}
	for i, d := range disks {
		if d.CDROM {
			taken[i] = ports.next(true)
		}
	}
	if ports.more {
		a = append(a, "-device", jsonArg(obj{"driver": "ich9-ahci", "id": "sata2"}))
	}
	for i, d := range disks {
		dev := obj{"id": d.ID, "bootindex": i + 1}
		if d.node != nil {
			a = append(append(a, d.args...), "-blockdev", jsonArg(d.node))
			dev["drive"] = d.Node()
		}
		switch {
		case d.CDROM:
			dev["driver"], dev["bus"] = "ide-cd", taken[i]
		case d.Bus == "virtio":
			dev["driver"] = "virtio-blk-pci"
		case d.Bus == "nvme": // the only type that Windows Setup knows with 4096-byte sectors
			dev["driver"], dev["serial"], dev["logical_block_size"], dev["physical_block_size"] = "nvme", d.ID, 4096, 4096
		default:
			dev["driver"], dev["bus"] = "ide-hd", taken[i]
		}
		if (d.CDROM || d.remote) && d.Bus != "nvme" {
			// The VM stops when the disk does not answer, instead of getting an error
			// that its system may not survive.
			dev["werror"], dev["rerror"] = "stop", "stop"
			if d.CDROM && !d.remote {
				delete(dev, "werror")
				delete(dev, "rerror")
			}
		}
		a = append(a, "-device", jsonArg(dev))
	}
	return a
}

// ports hands out the SATA ports: six of the machine, then six of a second
// controller. Hard disks count from the first, CD/DVD drives from the last.
type ports struct {
	used map[string]bool
	more bool
}

const maxSATA = 12

func newPorts() *ports { return &ports{used: map[string]bool{}} }

func (p *ports) next(fromEnd bool) string {
	for _, c := range []string{"ide", "sata2"} {
		for i := range 6 {
			if fromEnd {
				i = 5 - i
			}
			if n := fmt.Sprintf("%s.%d", c, i); !p.used[n] {
				p.used[n] = true
				p.more = p.more || c == "sata2"
				return n
			}
		}
	}
	return "ide.0" // QEMU refuses it. The server never allows that many
}

// ---- block storage ----

func (v *vmManager) secret(id, value, format string) (string, []string, error) {
	name := "pw-" + id
	f := v.file(name)
	if err := os.WriteFile(f, []byte(value), 0o600); err != nil {
		return "", nil, err
	}
	return name, []string{"-object", jsonArg(obj{"qom-type": "secret", "id": name, "file": f, "format": format})}, nil
}

func (v *vmManager) openSAN(ctx context.Context, id string, s *proto.SANDisk) (obj, []string, error) {
	if len(s.Hosts) == 0 {
		return nil, nil, errors.New("the connection has no address")
	}
	var args []string
	switch s.Kind {
	case proto.SANiSCSI:
		n := obj{"driver": "iscsi", "transport": "tcp", "portal": s.Hosts[0], "target": s.Target, "lun": s.LUN,
			"timeout": diskTimeout, "cache": obj{"direct": true}, "discard": "unmap"}
		if s.Initiator != "" {
			n["initiator-name"] = s.Initiator
		}
		if s.User != "" {
			name, a, err := v.secret(id, s.Password, "raw")
			if err != nil {
				return nil, nil, err
			}
			n["user"], n["password-secret"], args = s.User, name, a
		}
		return n, args, nil
	case proto.SANNVMe:
		dev, err := connectNVMe(ctx, s)
		if err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(v.file("nvme-"+id), []byte(s.Target), 0o600); err != nil {
			return nil, nil, err
		}
		return hostDevice(dev), nil, nil
	case proto.SANCeph:
		conf := v.file("ceph-" + id + ".conf")
		auth := "none"
		if s.Password != "" {
			auth = "cephx"
		}
		// Without this limit a VM would hang in the middle of a request instead of being halted.
		body := fmt.Sprintf("[global]\nauth_client_required = %s\nrados_osd_op_timeout = %d\nrados_mon_op_timeout = %d\nclient_mount_timeout = %d\nkeyring = /dev/null\nlog_to_stderr = false\n", auth, diskTimeout, diskTimeout, diskTimeout)
		if err := os.WriteFile(conf, []byte(body), 0o600); err != nil {
			return nil, nil, err
		}
		n := obj{"driver": "rbd", "pool": s.Pool, "image": s.Image, "conf": conf, "auth-client-required": []string{auth},
			"cache": obj{"direct": true}, "discard": "unmap"}
		var hosts []obj
		for _, x := range s.Hosts {
			h, p, err := net.SplitHostPort(x)
			if err != nil {
				return nil, nil, err
			}
			hosts = append(hosts, obj{"host": h, "port": p})
		}
		n["server"] = hosts
		if s.Snapshot != "" {
			n["snapshot"] = s.Snapshot
		}
		if s.Namespace != "" {
			n["namespace"] = s.Namespace
		}
		if s.User != "" {
			n["user"] = s.User
		}
		if s.Password != "" {
			name, a, err := v.secret(id, s.Password, "base64")
			if err != nil {
				return nil, nil, err
			}
			n["key-secret"], args = name, a
		}
		return n, args, nil
	}
	return nil, nil, fmt.Errorf("unknown kind of block storage %q", s.Kind)
}

// connectNVMe uses the kernel, as QEMU can't connect to NVMe over the network.
func connectNVMe(ctx context.Context, s *proto.SANDisk) (string, error) {
	if out, err := trace.Plain(ctx, "modprobe", "nvme-tcp").CombinedOutput(); err != nil {
		return "", fmt.Errorf("could not load NVMe over TCP: %s", strings.TrimSpace(string(out)))
	}
	host, port, err := net.SplitHostPort(s.Hosts[0])
	if err != nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(rctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("the address %s was not found", host)
	}
	if nvmeDevice(s.Target, s.LUN) == "" {
		a := []string{"connect", "--transport=tcp", "--traddr=" + ips[0].String(), "--trsvcid=" + port, "--nqn=" + s.Target,
			"--hostnqn=" + s.Initiator, "--hostid=" + s.HostID, "--reconnect-delay=5", "--ctrl-loss-tmo=-1", fmt.Sprintf("--fast_io_fail_tmo=%d", diskTimeout)}
		if s.Password != "" {
			a = append(a, "--dhchap-secret="+s.Password)
		}
		if err := run(ctx, "nvme", a...); err != nil {
			if s.Password != "" { // the message repeats the command
				err = errors.New(strings.ReplaceAll(err.Error(), s.Password, "..."))
			}
			return "", fmt.Errorf("the storage at %s can't be reached, has no target %s, or doesn't accept this client (%w)", s.Hosts[0], s.Target, err)
		}
	}
	for range 50 {
		if d := nvmeDevice(s.Target, s.LUN); d != "" {
			return d, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	disconnectNVMe(s.Target)
	return "", fmt.Errorf("the storage has no namespace %d in %s", s.LUN, s.Target)
}

func nvmeDevice(nqn string, ns int) string {
	l, _ := filepath.Glob("/sys/class/block/nvme*n*/nsid")
	for _, f := range l {
		dir := filepath.Dir(f)
		name := filepath.Base(dir)
		if strings.Contains(strings.TrimPrefix(name, "nvme"), "c") { // one path of several, nvme0c0n1
			continue
		}
		if readFile(dir+"/device/subsysnqn") == nqn && readFile(f) == strconv.Itoa(ns) {
			return "/dev/" + name
		}
	}
	return ""
}

func disconnectNVMe(nqn string) {
	if err := run(context.Background(), "nvme", "disconnect", "--nqn="+nqn); err != nil {
		log.Print(err)
	}
}

// fromNetwork tells that a block device is block storage that this agent connected.
func fromNetwork(name string) bool {
	if !strings.HasPrefix(name, "nvme") {
		return false
	}
	dir := "/sys/class/block/" + name + "/device/"
	l, _ := filepath.Glob(dir + "nvme*/transport") // below a subsystem
	for _, f := range append(l, dir+"transport") {
		if t := readFile(f); t != "" && t != "pcie" && t != "apple-nvme" {
			return true
		}
	}
	return false
}

// closeDisks undoes openDisks.
func (v *vmManager) closeDisks(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	mine, _ := filepath.Glob(v.file("nvme-*"))
	for _, f := range mine {
		n := readFile(f)
		os.Remove(f)
		if slices.Contains(networkNVMe(), n) && !v.nvmeInUse(n) {
			disconnectNVMe(n)
		}
	}
	l, _ := os.ReadDir(v.mountDir())
	for _, e := range l {
		dir := filepath.Join(v.mountDir(), e.Name())
		if isMounted(dir) {
			// A server that is gone must not hold this up for long.
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if trace.Command(ctx, "umount", dir).Run() != nil {
				trace.Plain(ctx, "umount", "-l", dir).Run()
			}
			cancel()
		}
		os.Remove(dir)
	}
	for _, p := range []string{"pw-*", "ceph-*.conf"} {
		l, _ := filepath.Glob(v.file(p))
		for _, f := range l {
			os.Remove(f)
		}
	}
	keys, _ := filepath.Glob(v.file("tls-*"))
	for _, d := range keys {
		os.RemoveAll(d)
	}
}

// nvmeInUse tells that the VM or a container still has a disk of this target.
func (v *vmManager) nvmeInUse(nqn string) bool {
	for _, p := range []string{v.file("nvme-*"), "/run/orch/nvme-*", "/run/orch/vm-*/nvme-*", "/run/orch-local/nvme-*", "/run/orch-local/vm-*/nvme-*", "/run/orch-ct/*/nvme-*"} {
		l, _ := filepath.Glob(p)
		if slices.ContainsFunc(l, func(f string) bool { return readFile(f) == nqn }) {
			return true
		}
	}
	return false
}

func networkNVMe() []string {
	var out []string
	l, _ := filepath.Glob("/sys/class/nvme/nvme*")
	for _, d := range l {
		if t := readFile(d + "/transport"); t == "tcp" {
			out = appendNew(out, readFile(d+"/subsysnqn"))
		}
	}
	return out
}

// ---- while the VM runs ----

// diskState is what QEMU knows about a disk.
type diskState struct {
	size   uint64
	failed string // ok, failed or nospace
}

func (v *vmManager) diskStates(q *qmp) map[string]diskState {
	out := map[string]diskState{}
	b, err := q.call(context.Background(), "query-block", nil)
	if err != nil {
		return out
	}
	var l []struct {
		Qdev     string `json:"qdev"`
		IOStatus string `json:"io-status"`
		Inserted *struct {
			Image struct {
				Size uint64 `json:"virtual-size"`
			} `json:"image"`
		} `json:"inserted"`
	}
	json.Unmarshal(b, &l)
	for _, x := range l {
		s := diskState{failed: x.IOStatus}
		if x.Inserted != nil {
			s.size = x.Inserted.Image.Size
		}
		id := x.Qdev
		if i := strings.Index(id, "/peripheral/"); i >= 0 {
			id, _, _ = strings.Cut(id[i+len("/peripheral/"):], "/")
		}
		out[id] = s
	}
	return out
}

// resumeDisks lets a VM go on that was halted because a disk did not answer.
// If the disk is still away, QEMU halts it again.
func (v *vmManager) resumeDisks() {
	v.mu.Lock()
	q, halted := v.q, v.diskDown
	v.mu.Unlock()
	if q != nil && halted {
		q.call(context.Background(), "cont", nil)
	}
}

// media changes what is in a CD/DVD drive of the running VM.
func (v *vmManager) media(ctx context.Context, in *proto.ChangeMedia) error {
	v.op.Lock()
	defer v.op.Unlock()
	q, err := v.conn()
	if err != nil {
		return err
	}
	v.mu.Lock()
	have := v.cfg.Disk(in.Disk.ID)
	known := have != nil && have.CDROM
	v.mu.Unlock()
	if !known || !in.Disk.CDROM {
		return errors.New("the running VM has no such CD/DVD drive. It gets it at its next start")
	}
	var next *vmDisk
	if !in.Disk.Empty() {
		if in.Source == nil {
			return errors.New("the server did not say where the disc is")
		}
		if next, err = v.openDisk(ctx, in.Disk, in.Source); err != nil {
			return fmt.Errorf("%s: %w", in.Source.Label, err)
		}
	}
	id := obj{"id": in.Disk.ID}
	if _, err := q.call(ctx, "blockdev-open-tray", obj{"id": in.Disk.ID, "force": true}); err != nil {
		return err
	}
	if _, err := q.call(ctx, "blockdev-remove-medium", id); err != nil {
		return err
	}
	q.call(ctx, "blockdev-del", obj{"node-name": in.Disk.Node()}) // fails when the drive was empty
	label := ""
	if next != nil {
		if _, err = q.call(ctx, "blockdev-add", next.node); err == nil {
			_, err = q.call(ctx, "blockdev-insert-medium", obj{"id": in.Disk.ID, "node-name": in.Disk.Node()})
		}
		label = in.Source.Label
	}
	q.call(ctx, "blockdev-close-tray", id)
	now := in.Disk
	if err != nil {
		now, label = proto.VMDisk{ID: in.Disk.ID, CDROM: true}, ""
	}
	v.mu.Lock()
	// A new copy: the status that is on its way to the server points to the old one.
	cfg := *v.cfg
	cfg.Disks = append([]proto.VMDisk{}, v.cfg.Disks...)
	*cfg.Disk(in.Disk.ID) = now
	v.cfg = &cfg
	ses := v.session
	labels := map[string]string{}
	for k, x := range ses.Labels {
		labels[k] = x
	}
	labels[in.Disk.ID] = label
	ses.Labels = labels
	v.mu.Unlock()
	b, _ := json.Marshal(&cfg)
	os.WriteFile(v.file("vm.json"), b, 0o600)
	v.setSession(ses)
	v.poll()
	return err
}

// testDisk opens a disk the way a VM would, and closes it again.
func (v *vmManager) testDisk(ctx context.Context, s *proto.DiskSource) (*proto.DiskInfo, error) {
	v.op.Lock()
	defer v.op.Unlock()
	if _, err := v.conn(); err == nil {
		return nil, errors.New("the VM on this client is running. Test with another client, or shut the VM down first")
	}
	defer v.closeDisks(ctx)
	d, err := v.openDisk(ctx, proto.VMDisk{ID: "test", Kind: proto.DiskSAN}, s)
	if err != nil {
		return nil, err
	}
	return imageInfo(ctx, d)
}

// imageInfo asks for the size and format of an open disk.
func imageInfo(ctx context.Context, d *vmDisk) (*proto.DiskInfo, error) {
	objects, name := d.imgArgs()
	args := append([]string{"info", "--output=json"}, objects...)
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := trace.Command(ctx, "qemu-img", append(args, name)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, errors.New("the storage did not answer in time")
	}
	if err != nil {
		return nil, errors.New(qemuError(stderr.String()))
	}
	var info struct {
		Size   uint64 `json:"virtual-size"`
		Format string `json:"format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, err
	}
	return &proto.DiskInfo{Bytes: info.Size, Format: info.Format}, nil
}

// startError names the disk that QEMU could not open.
func startError(log string, src map[string]*proto.DiskSource) string {
	for id, s := range src {
		if s != nil && strings.Contains(log, `"node-name":"`+id+`n"`) {
			return s.Label + ": " + qemuError(log)
		}
	}
	return qemuError(log)
}

// qemuError leaves out the long description of the disk in front of the reason.
func qemuError(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "}': "); i >= 0 {
		s = s[i+4:]
	}
	if s == "" {
		return "the disk could not be opened"
	}
	return s
}
