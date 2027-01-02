package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// sanManager exports drives with the kernel's own iSCSI target. Its settings
// live in the kernel, so an export goes on when this program restarts.
type sanManager struct {
	root   string // of configfs' target directory
	file   string // the applied configuration
	notify func()

	op  sync.Mutex
	mu  sync.Mutex
	cfg *proto.SANConfig
	st  proto.SANStatus
	was map[string][3]uint64 // sectors read and written, time
}

func newSAN(runDir string, notify func()) *sanManager {
	return &sanManager{root: "/sys/kernel/config/target", file: filepath.Join(runDir, "san.json"), notify: notify, was: map[string][3]uint64{}}
}

func (m *sanManager) status() *proto.SANStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg == nil {
		return nil
	}
	st := m.st
	return &st
}

// busy says why nothing else may use the drives now.
func (m *sanManager) busy() error {
	if m.status() != nil {
		return errors.New("this client's drives are exported over iSCSI")
	}
	return nil
}

func (m *sanManager) iscsi(iqn string) string { return m.root + "/iscsi/" + iqn }

// apply exports exactly the drives in c.
func (m *sanManager) apply(ctx context.Context, c *proto.SANConfig) error {
	m.op.Lock()
	defer m.op.Unlock()
	var old proto.SANConfig
	b, _ := os.ReadFile(m.file)
	same := json.Unmarshal(b, &old) == nil && reflect.DeepEqual(&old, c)
	for _, t := range c.Targets {
		if readFile(m.iscsi(t.IQN)+"/tpgt_1/enable") != "1" {
			same = false
		}
	}
	errs := map[string]string{}
	if !same {
		m.clear()
		if len(c.Targets) > 0 {
			for _, x := range []string{"target_core_iblock", "iscsi_target_mod"} {
				os.MkdirAll("/etc/target", 0o700) // the module complains on the screen without it
				if out, err := trace.Plain(ctx, "modprobe", x).CombinedOutput(); err != nil {
					return fmt.Errorf("could not load the iSCSI target: %s", strings.TrimSpace(string(out)))
				}
			}
			if err := mkdir(m.root + "/iscsi"); err != nil {
				return err
			}
		}
		for i, t := range c.Targets {
			err := m.export(ctx, c, i, t)
			trace.Note(ctx, "configfs: export "+t.Disk+" as "+t.IQN, "", err)
			if err != nil {
				errs[t.IQN] = err.Error()
				m.remove(t.IQN)
			}
		}
	}
	b, _ = json.Marshal(c)
	if len(errs) == 0 {
		os.WriteFile(m.file, b, 0o600) // holds a password
	}
	m.mu.Lock()
	m.cfg = c
	if len(c.Targets) == 0 {
		m.cfg = nil
	}
	m.st = proto.SANStatus{Targets: []proto.SANTargetStatus{}, Peers: []string{}}
	for _, t := range c.Targets {
		m.st.Targets = append(m.st.Targets, proto.SANTargetStatus{IQN: t.IQN, Disk: t.Disk, Error: errs[t.IQN], Computers: []string{}})
	}
	m.mu.Unlock()
	m.poll()
	if n := len(errs); n > 0 && n == len(c.Targets) {
		for _, e := range errs {
			return errors.New(e)
		}
	}
	return nil
}

func mkdir(p string) error {
	if err := os.Mkdir(p, 0o755); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

func (m *sanManager) export(ctx context.Context, c *proto.SANConfig, i int, t proto.SANTarget) error {
	if err := checkFree(ctx, t.Disk); err != nil {
		return err
	}
	dev, err := filepath.EvalSymlinks(t.Disk)
	if err != nil {
		return errors.New("the drive is not in this client any more")
	}
	store := fmt.Sprintf("%s/core/iblock_%d", m.root, i)
	tpg := m.iscsi(t.IQN) + "/tpgt_1"
	// Computers recognize a drive by this number, so it must not change.
	serial := fmt.Sprintf("%x", sha256.Sum256([]byte(t.Disk)))[:32]
	name := t.Name
	if len(name) > 16 {
		name = name[:16]
	}
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	control := "udev_path=" + dev
	if c.ReadOnly {
		control += ",readonly=1"
	}
	for _, d := range []string{store, store + "/drive"} {
		if err := mkdir(d); err != nil {
			return err
		}
	}
	type kv struct{ file, value string }
	set := func(l ...kv) error {
		for _, x := range l {
			if err := os.WriteFile(x.file, []byte(x.value), 0o644); err != nil {
				return fmt.Errorf("could not export %s: %w", dev, err)
			}
		}
		return nil
	}
	if err := set(kv{store + "/drive/control", control}, kv{store + "/drive/enable", "1"}, kv{store + "/drive/wwn/vpd_unit_serial", serial}); err != nil {
		return err
	}
	if name != "" { // only shown, and not every kernel lets it change
		os.WriteFile(store+"/drive/wwn/product_id", []byte(name), 0o644)
	}
	for _, d := range []string{m.iscsi(t.IQN), tpg, tpg + "/lun/lun_0"} {
		if err := mkdir(d); err != nil {
			return err
		}
	}
	if err := os.Symlink(store+"/drive", tpg+"/lun/lun_0/drive"); err != nil {
		return err
	}
	l := []kv{{tpg + "/attrib/authentication", flag(c.User != "")}, {tpg + "/attrib/generate_node_acls", "1"},
		{tpg + "/attrib/demo_mode_write_protect", flag(c.ReadOnly)}}
	if c.User != "" {
		l = append(l, kv{tpg + "/auth/userid", c.User}, kv{tpg + "/auth/password", c.Password})
	}
	if err := set(l...); err != nil {
		return err
	}
	if err := mkdir(tpg + "/np/0.0.0.0:3260"); err != nil {
		return err
	}
	return set(kv{tpg + "/enable", "1"})
}

// remove ends one target. Its connections end too.
func (m *sanManager) remove(iqn string) {
	t := m.iscsi(iqn)
	tpg := t + "/tpgt_1"
	os.WriteFile(tpg+"/enable", []byte("0"), 0o644)
	links, _ := filepath.Glob(tpg + "/lun/lun_*/*")
	for _, l := range links {
		if st, err := os.Lstat(l); err == nil && st.Mode()&os.ModeSymlink != 0 {
			if store, err := os.Readlink(l); err == nil {
				defer func() {
					store = filepath.Join(m.root, strings.TrimPrefix(store[strings.LastIndex(store, "core/"):], "/"))
					os.Remove(store)
					os.Remove(filepath.Dir(store))
				}()
			}
			os.Remove(l)
		}
	}
	for _, g := range []string{tpg + "/lun/lun_*", tpg + "/np/*", tpg, t} {
		l, _ := filepath.Glob(g)
		for _, d := range l {
			os.Remove(d)
		}
	}
}

func (m *sanManager) clear() {
	l, _ := filepath.Glob(m.root + "/iscsi/iqn.*")
	for _, t := range l {
		m.remove(filepath.Base(t))
	}
	// Drives that were set up without getting a target.
	l, _ = filepath.Glob(m.root + "/core/iblock_*/drive")
	for _, d := range l {
		os.Remove(d)
		os.Remove(filepath.Dir(d))
	}
	os.Remove(m.file)
}

func (m *sanManager) loop() {
	for {
		time.Sleep(time.Second)
		m.op.Lock()
		if m.status() != nil {
			m.poll()
		}
		m.op.Unlock()
	}
}

// poll reads who is connected, and lets nobody else in while a drive is in use.
func (m *sanManager) poll() {
	m.mu.Lock()
	cfg, prev := m.cfg, m.st.Targets
	m.mu.Unlock()
	if cfg == nil {
		return
	}
	next := proto.SANStatus{Targets: []proto.SANTargetStatus{}, Peers: peers()}
	changed := false
	for i, t := range cfg.Targets {
		x := proto.SANTargetStatus{IQN: t.IQN, Disk: t.Disk, Error: prev[i].Error, Computers: []string{}}
		tpg := m.iscsi(t.IQN) + "/tpgt_1"
		x.Computers = append(x.Computers, sessions(tpg)...)
		if !cfg.Shared && x.Error == "" {
			oneAtATime(tpg, len(x.Computers) > 0)
		}
		if dev, err := filepath.EvalSymlinks(t.Disk); err == nil {
			f := strings.Fields(readFile("/sys/class/block/" + filepath.Base(dev) + "/stat"))
			if len(f) > 6 {
				var r, w uint64
				fmt.Sscan(f[2], &r)
				fmt.Sscan(f[6], &w)
				now, old := uint64(time.Now().UnixNano()), m.was[t.IQN]
				if s := float64(now-old[2]) / 1e9; old[2] > 0 && s > 0 && r >= old[0] && w >= old[1] {
					x.ReadPS, x.WritePS = float64(r-old[0])*512/s, float64(w-old[1])*512/s
				}
				x.ReadTot, x.WriteTot = r*512, w*512
				m.was[t.IQN] = [3]uint64{r, w, now}
			}
		}
		changed = changed || len(x.Computers) != len(prev[i].Computers)
		next.Targets = append(next.Targets, x)
	}
	m.mu.Lock()
	m.st = next
	m.mu.Unlock()
	if changed {
		m.notify()
	}
}

// sessions are the names of the computers that are connected to a target.
func sessions(tpg string) []string {
	var l []string
	for _, n := range strings.FieldsFunc(readFile(tpg+"/dynamic_sessions"), func(r rune) bool { return r == '\n' || r == 0 }) {
		l = append(l, strings.TrimSpace(n))
	}
	return l
}

// oneAtATime lets nobody else in while a computer is connected. Without generated
// permissions the kernel refuses every new computer. The permission of the
// connected one has to end with its connection.
func oneAtATime(tpg string, taken bool) {
	want := "1"
	if taken {
		want = "0"
	}
	if readFile(tpg+"/attrib/generate_node_acls") != want {
		os.WriteFile(tpg+"/attrib/generate_node_acls", []byte(want), 0o644)
		if want == "0" {
			os.WriteFile(tpg+"/attrib/cache_dynamic_acls", []byte("0"), 0o644)
		}
	}
}

func peers() []string { return peersOf(3260) }

// peersOf lists the addresses that are connected to a port of this machine.
func peersOf(port int) []string {
	out, _ := exec.Command("ss", "-Htn", "state", "established", "sport", "=", fmt.Sprintf(":%d", port)).Output()
	l := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 4 {
			ip := f[3]
			if i := strings.LastIndex(ip, ":"); i > 0 {
				ip = ip[:i]
			}
			l = appendNew(l, strings.Trim(ip, "[]"))
		}
	}
	return l
}
