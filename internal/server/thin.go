package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Thin storage: a drive of this server as an LVM thin pool. Its volumes share
// what they have in common. Clients reach them over iSCSI or NVMe over TCP,
// each one only while it uses them.

// Pool is a thin storage. Its volume group has the name VG().
type Pool struct {
	ID   string `json:"id"` // "t" and 8 hex digits
	Name string `json:"name"`
}

type poolLive struct {
	Online  bool    `json:"online"`
	Error   string  `json:"error,omitempty"`
	Total   uint64  `json:"total"`
	Percent float64 `json:"percent"` // that is used
	// Meta is the same for the room that keeps track of the differences.
	Meta float64 `json:"meta"`
}

const (
	thinFS     = "lvm" // what formatRequest.FSType says for a thin storage
	poolLV     = "pool"
	fullAt     = 90 // percent. No new copies from here on
	maxVolName = 80
)

var poolIDRE = regexp.MustCompile(`^t[0-9a-f]{8}$`)

func (p *Pool) VG() string { return "orch" + p.ID }

func (s *State) pool(id string) *Pool {
	for _, p := range s.Pools {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (s *Server) poolLive(id string) poolLive {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	l, known := s.pools[id]
	if !known {
		l.Error = "it was not checked yet"
	}
	return l
}

func (s *Server) lvm(name string, args ...string) error {
	return s.sys.runFor(2*time.Minute, "", name, args...)
}

// readPools asks LVM for the state of the thin storages.
func (s *Server) readPools() {
	st := s.store.Get()
	if len(st.Pools) == 0 {
		return
	}
	out, err := s.sys.run("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "-o", "vg_name,lv_name,lv_size,data_percent,metadata_percent,lv_active", "-S", "lv_name="+poolLV)
	next := parsePools(out, st.Pools)
	if err != nil {
		for id := range next {
			next[id] = poolLive{Error: "LVM does not answer"}
		}
	}
	for id, l := range next {
		if !l.Online && l.Error == "" {
			if s.lvm("lvchange", "-ay", "-K", st.pool(id).VG()+"/"+poolLV) != nil {
				l.Error = "the drive has errors, so it could not be opened"
				next[id] = l
			}
		}
	}
	s.poolMu.Lock()
	s.pools = next
	s.poolMu.Unlock()
}

func parsePools(out string, pools []*Pool) map[string]poolLive {
	var in struct {
		Report []struct {
			LV []struct {
				VG     string `json:"vg_name"`
				Size   string `json:"lv_size"`
				Data   string `json:"data_percent"`
				Meta   string `json:"metadata_percent"`
				Active string `json:"lv_active"`
			} `json:"lv"`
		} `json:"report"`
	}
	if i := strings.Index(out, "{"); i >= 0 { // warnings come first
		json.NewDecoder(strings.NewReader(out[i:])).Decode(&in)
	}
	l := map[string]poolLive{}
	for _, p := range pools {
		x := poolLive{Error: "the drive is not plugged in"}
		for _, r := range in.Report {
			for _, v := range r.LV {
				if v.VG == p.VG() {
					x = poolLive{Online: v.Active == "active"}
					x.Total, _ = strconv.ParseUint(v.Size, 10, 64)
					x.Percent, _ = strconv.ParseFloat(v.Data, 64)
					x.Meta, _ = strconv.ParseFloat(v.Meta, 64)
				}
			}
		}
		l[p.ID] = x
	}
	return l
}

func (s *Server) watchPools() {
	for {
		s.readPools()
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

// makePool turns an empty partition into a thin storage.
func (s *Server) makePool(dev, name string) (*Pool, error) {
	p := &Pool{ID: "t" + randomHex(4), Name: name}
	steps := [][]string{
		{"pvcreate", "-ff", "-y", dev},
		{"vgcreate", "-y", p.VG(), dev},
		// A little stays free, which LVM needs to repair the pool.
		{"lvcreate", "-y", "-l", "99%FREE", "--type", "thin-pool", "-n", poolLV, p.VG()},
		// When it is full, the VMs are to stop at once instead of waiting for a minute.
		{"lvchange", "--errorwhenfull", "y", p.VG() + "/" + poolLV},
	}
	for i, c := range steps {
		if err := s.lvm(c[0], c[1:]...); err != nil {
			if i > 1 {
				s.lvm("vgremove", "-f", "-y", p.VG())
			}
			if i > 0 {
				s.lvm("pvremove", "-ff", "-y", dev)
			}
			return nil, fmt.Errorf("the thin storage could not be made: %w", err)
		}
	}
	if err := s.store.Update(func(st *State) error { st.Pools = append(st.Pools, p); return nil }); err != nil {
		return nil, err
	}
	s.readPools()
	return p, nil
}

func (s *State) freePoolName(id, name string) error {
	if name == "" || len(name) > 40 || unsafeText.MatchString(name) {
		return errors.New("give the thin storage a name of up to 40 letters, digits and spaces")
	}
	for _, p := range s.Pools {
		if p.ID != id && strings.EqualFold(p.Name, name) {
			return errors.New("another thin storage already has that name")
		}
	}
	return nil
}

func (s *Server) poolRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/pools/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in Pool
		if readJSON(w, r, &in) && s.save(w, func(st *State) error {
			p := st.pool(r.PathValue("id"))
			if p == nil {
				return errors.New("no such thin storage")
			}
			if err := st.freePoolName(p.ID, strings.TrimSpace(in.Name)); err != nil {
				return err
			}
			p.Name = strings.TrimSpace(in.Name)
			return nil
		}) {
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
	mux.HandleFunc("DELETE /api/pools/{id}", func(w http.ResponseWriter, r *http.Request) {
		var p Pool
		if !s.save(w, func(st *State) error {
			x := st.pool(r.PathValue("id"))
			if x == nil {
				return errors.New("no such thin storage")
			}
			if err := st.placeFree(x.ID); err != nil {
				return err
			}
			p = *x
			st.Pools = slices.DeleteFunc(st.Pools, func(y *Pool) bool { return y.ID == x.ID })
			return nil
		}) {
			return
		}
		var err error
		if s.poolLive(p.ID).Online {
			dev, _ := s.sys.run("vgs", "--noheadings", "-o", "pv_name", p.VG())
			if err = s.lvm("vgremove", "-f", "-y", p.VG()); err == nil && strings.TrimSpace(dev) != "" {
				err = s.lvm("pvremove", "-y", strings.TrimSpace(dev))
			}
		}
		s.events.add(r.Context(), 0, "Thin storage "+p.Name+" removed", err)
		if err != nil {
			httpError(w, http.StatusConflict, fmt.Errorf("it is not in the list any more, but its drive could not be emptied: %w", err))
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}

// ---- exports ----

// volumeExport is a volume that one client reaches. The kernel offers a volume
// only once, so a client that only reads gets a snapshot of it.
type volumeExport struct {
	name, dev string // name is unique and safe in an IQN
	origin    string
	client    *Client
	via       string
	readOnly  bool
}

func exportOf(c *Client, u *DiskUse) volumeExport {
	n := u.File
	if u.ReadOnly {
		n += fmt.Sprintf("-read-%d", c.ID)
	}
	return volumeExport{name: n, origin: "orch" + u.Pool + "/" + u.File, dev: "/dev/orch" + u.Pool + "/" + n, client: c, via: u.Via, readOnly: u.ReadOnly}
}

const iqnPrefix, nqnPrefix = "iqn.2026-12.lan.orch.server:", "nqn.2026-12.lan.orch.server:"

// source is what the client needs to connect.
func (x volumeExport) source(st *State) *proto.SANDisk {
	m := hmac.New(sha256.New, st.Secret)
	fmt.Fprintf(m, "volume|%s|%d", x.name, x.client.ID)
	key := hex.EncodeToString(m.Sum(nil))
	d := &proto.SANDisk{Kind: x.via, Hosts: []string{st.Settings.IP() + ":" + defaultPorts[x.via]}}
	if x.via == proto.SANNVMe {
		// The name of the client is the key. Nobody else can guess it.
		d.Target, d.LUN = nqnPrefix+x.name, 1
		d.Initiator, d.HostID = fmt.Sprintf("nqn.2026-12.lan.orch:client-%d-%s", x.client.ID, key[:32]), uuidOf("nvme-host|"+key)
		return d
	}
	d.Target, d.Initiator = iqnPrefix+x.name, fmt.Sprintf("iqn.2026-12.lan.orch:client-%d", x.client.ID)
	d.User, d.Password = fmt.Sprintf("client-%d", x.client.ID), key[:32]
	return d
}

func uuidOf(s string) string {
	h := sha256.Sum256([]byte(s))
	h[6], h[8] = h[6]&0x0f|0x40, h[8]&0x3f|0x80
	u := hex.EncodeToString(h[:16])
	return u[:8] + "-" + u[8:12] + "-" + u[12:16] + "-" + u[16:20] + "-" + u[20:]
}

// kernelExports sets up the kernel's own iSCSI and NVMe targets below root,
// which is /sys/kernel/config except in tests.
type kernelExports struct {
	root string
	load func(modules ...string) error
}

type setting struct{ file, value string }

func writeSettings(l ...setting) error {
	for _, x := range l {
		if err := os.WriteFile(x.file, []byte(x.value), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func makeDirs(l ...string) error {
	for _, d := range l {
		if err := os.Mkdir(d, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func link(to, from string) error {
	if err := os.Symlink(to, from); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

func (k *kernelExports) have() map[string]bool {
	out := map[string]bool{}
	l, _ := filepath.Glob(k.root + "/target/iscsi/" + iqnPrefix + "*")
	for _, d := range l {
		if b, _ := os.ReadFile(d + "/tpgt_1/enable"); strings.TrimSpace(string(b)) == "1" {
			out[proto.SANiSCSI+"|"+strings.TrimPrefix(filepath.Base(d), iqnPrefix)] = true
		} else {
			out[proto.SANiSCSI+"|"+strings.TrimPrefix(filepath.Base(d), iqnPrefix)] = false
		}
	}
	l, _ = filepath.Glob(k.root + "/nvmet/subsystems/" + nqnPrefix + "*")
	for _, d := range l {
		_, err := os.Lstat(k.root + "/nvmet/ports/1/subsystems/" + filepath.Base(d))
		out[proto.SANNVMe+"|"+strings.TrimPrefix(filepath.Base(d), nqnPrefix)] = err == nil
	}
	return out
}

// sync exports exactly these volumes. What is exported already stays as it is.
func (k *kernelExports) sync(st *State, want []volumeExport, activate func(volumeExport) error, gone func(name string)) error {
	have := k.have()
	var errs []error
	for _, x := range want {
		key := x.via + "|" + x.name
		whole, there := have[key]
		delete(have, key)
		if whole {
			continue
		}
		if there { // it was not finished
			k.remove(x.via, x.name)
		}
		err := activate(x)
		if err == nil {
			if x.via == proto.SANNVMe {
				err = k.addNVMe(st, x)
			} else {
				err = k.addISCSI(st, x)
			}
		}
		if err != nil {
			k.remove(x.via, x.name)
			errs = append(errs, fmt.Errorf("could not offer %s to the client: %w", x.name, err))
		}
	}
	for key := range have {
		via, name, _ := strings.Cut(key, "|")
		k.remove(via, name)
		gone(name)
	}
	return errors.Join(errs...)
}

func (k *kernelExports) addISCSI(st *State, x volumeExport) error {
	os.MkdirAll("/etc/target", 0o700) // the module complains without it
	if err := k.load("target_core_iblock", "iscsi_target_mod"); err != nil {
		return err
	}
	d := x.source(st)
	root := k.root + "/target"
	store := root + "/core/iblock_90/" + x.name
	tpg := root + "/iscsi/" + d.Target + "/tpgt_1"
	acl := tpg + "/acls/" + d.Initiator
	control := "udev_path=" + x.dev
	if x.readOnly {
		control += ",readonly=1"
	}
	if err := makeDirs(filepath.Dir(store), store); err != nil {
		return err
	}
	if err := writeSettings(setting{store + "/control", control}, setting{store + "/enable", "1"},
		setting{store + "/wwn/vpd_unit_serial", strings.ReplaceAll(uuidOf("serial|"+x.name), "-", "")}); err != nil {
		return err
	}
	// Space that the VM frees goes back to the pool.
	writeSettings(setting{store + "/attrib/emulate_tpu", "1"})
	writeSettings(setting{store + "/attrib/emulate_tpws", "1"})
	if err := makeDirs(root+"/iscsi", root+"/iscsi/"+d.Target, tpg, tpg+"/lun/lun_0"); err != nil {
		return err
	}
	if err := link(store, tpg+"/lun/lun_0/volume"); err != nil {
		return err
	}
	if err := writeSettings(setting{tpg + "/attrib/authentication", "1"}, setting{tpg + "/attrib/generate_node_acls", "0"}); err != nil {
		return err
	}
	if err := makeDirs(acl); err != nil {
		return err
	}
	if err := writeSettings(setting{acl + "/auth/userid", d.User}, setting{acl + "/auth/password", d.Password}); err != nil {
		return err
	}
	if err := makeDirs(acl+"/lun_0", tpg+"/np/0.0.0.0:3260"); err != nil {
		return err
	}
	if err := link(tpg+"/lun/lun_0", acl+"/lun_0/volume"); err != nil {
		return err
	}
	return writeSettings(setting{tpg + "/enable", "1"})
}

func (k *kernelExports) addNVMe(st *State, x volumeExport) error {
	if err := k.load("nvmet", "nvmet-tcp"); err != nil {
		return err
	}
	d := x.source(st)
	root := k.root + "/nvmet"
	sub, port := root+"/subsystems/"+d.Target, root+"/ports/1"
	ns, host := sub+"/namespaces/1", root+"/hosts/"+d.Initiator
	if err := makeDirs(sub, ns, host); err != nil {
		return err
	}
	id := uuidOf("serial|" + x.name)
	if err := writeSettings(setting{sub + "/attr_allow_any_host", "0"}, setting{sub + "/attr_serial", strings.ReplaceAll(id, "-", "")[:20]},
		setting{ns + "/device_path", x.dev}, setting{ns + "/device_uuid", id}, setting{ns + "/enable", "1"}); err != nil {
		return err
	}
	if err := link(host, sub+"/allowed_hosts/"+d.Initiator); err != nil {
		return err
	}
	if _, err := os.Stat(port); err != nil {
		if err := makeDirs(port); err != nil {
			return err
		}
		if err := writeSettings(setting{port + "/addr_trtype", "tcp"}, setting{port + "/addr_adrfam", "ipv4"},
			setting{port + "/addr_traddr", "0.0.0.0"}, setting{port + "/addr_trsvcid", defaultPorts[proto.SANNVMe]}); err != nil {
			return err
		}
	}
	return link(sub, port+"/subsystems/"+d.Target)
}

// remove ends one export. Its connections end too.
func (k *kernelExports) remove(via, name string) {
	if via == proto.SANNVMe {
		nqn := nqnPrefix + name
		sub := k.root + "/nvmet/subsystems/" + nqn
		os.Remove(k.root + "/nvmet/ports/1/subsystems/" + nqn)
		hosts, _ := filepath.Glob(sub + "/allowed_hosts/*")
		for _, h := range hosts {
			os.Remove(h)
			os.Remove(k.root + "/nvmet/hosts/" + filepath.Base(h)) // fails while another volume needs it
		}
		os.WriteFile(sub+"/namespaces/1/enable", []byte("0"), 0o644)
		os.Remove(sub + "/namespaces/1")
		os.Remove(sub)
		return
	}
	t := k.root + "/target/iscsi/" + iqnPrefix + name
	tpg := t + "/tpgt_1"
	os.WriteFile(tpg+"/enable", []byte("0"), 0o644)
	// From the inside out.
	for _, g := range []string{"/acls/*/lun_0/volume", "/acls/*/lun_0", "/acls/*", "/lun/lun_0/volume", "/lun/lun_0", "/np/*", ""} {
		l, _ := filepath.Glob(tpg + g)
		for _, p := range l {
			os.Remove(p)
		}
	}
	os.Remove(t)
	os.Remove(k.root + "/target/core/iblock_90/" + name)
}

// syncVolumes offers the volumes that VMs and copies use, and no others.
func (s *Server) syncVolumes(st *State) error {
	if len(st.Pools) == 0 || s.sys.Dev {
		return nil
	}
	var want []volumeExport
	for _, c := range st.machines() {
		for i := range c.Uses {
			if u := &c.Uses[i]; u.Pool != "" && st.pool(u.Pool) != nil {
				want = append(want, exportOf(c, u))
			}
		}
	}
	return s.exports.sync(st, want, func(x volumeExport) error {
		if _, err := os.Stat(x.dev); err == nil {
			return nil
		}
		if x.readOnly {
			s.lvm("lvcreate", "-y", "-s", "-kn", "-n", x.name, x.origin) // it may be there already
		}
		if err := s.lvm("lvchange", "-ay", "-K", strings.TrimPrefix(x.dev, "/dev/")); err != nil {
			return errors.New("the volume is missing, or its drive is not plugged in")
		}
		s.sys.run("udevadm", "settle", "--timeout=10")
		return nil
	}, func(name string) {
		if readSnapRE.MatchString(name) {
			for _, p := range st.Pools {
				if _, err := os.Stat("/dev/" + p.VG() + "/" + name); err == nil {
					s.lvm("lvremove", "-f", "-y", p.VG()+"/"+name)
				}
			}
		}
	})
}

var readSnapRE = regexp.MustCompile(`-read-\d+$`)
