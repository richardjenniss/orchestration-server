package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Connection is block storage on a NAS or SAN that the VMs of the clients use
// directly. Its names can contain placeholders, so that one connection leads
// every client to a disk of its own.
type Connection struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`   // proto.SANiSCSI, SANNVMe or SANCeph
	Hosts     string `json:"hosts"`  // address, with a port if it is not the usual one. Ceph: several, with commas
	Target    string `json:"target"` // iSCSI: IQN. NVMe: NQN
	LUN       int    `json:"lun"`    // NVMe: number of the namespace
	Initiator string `json:"initiator"`
	User      string `json:"user"`
	Password  string `json:"password,omitempty"`
	Pool      string `json:"pool"`
	Namespace string `json:"namespace"`
	Image     string `json:"image"`

	// Exceptions are clients that differ, by client ID.
	Exceptions map[int]*ConnectionException `json:"exceptions,omitempty"`
}

// ConnectionException replaces what is not empty in it.
type ConnectionException struct {
	Target    string `json:"target"`
	LUN       *int   `json:"lun"`
	Initiator string `json:"initiator"`
	User      string `json:"user"`
	Password  string `json:"password,omitempty"`
	Image     string `json:"image"`
}

const (
	defaultIQN = "iqn.2026-12.lan.orch:{id}"
	defaultNQN = "nqn.2026-12.lan.orch:{id}"
)

var defaultPorts = map[string]string{proto.SANiSCSI: "3260", proto.SANNVMe: "4420", proto.SANCeph: "6789"}

func (s *State) connection(id string) *Connection {
	for _, c := range s.Connections {
		if c.ID == id {
			return c
		}
	}
	return nil
}

// ---- placeholders ----

var (
	placeholderRE = regexp.MustCompile(`\{[^{}]*\}`)
	storageKeyRE  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	notNameRE     = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

var placeholders = []string{"{id}", "{client}", "{name}", "{mac}", "{uuid}", "{serial}"}

func checkPlaceholders(t string) error {
	for _, p := range placeholderRE.FindAllString(t, -1) {
		if !slices.Contains(placeholders, p) {
			return fmt.Errorf("%s is not a known placeholder. Use %s", p, strings.Join(placeholders, ", "))
		}
	}
	if strings.ContainsAny(placeholderRE.ReplaceAllString(t, ""), "{}") {
		return errors.New("a placeholder needs both brackets, like {id}")
	}
	return nil
}

// storageKey is what {id} stands for: the UUID, or the MAC address when that is
// missing or shared. It is saved, so a change of hardware doesn't change it.
func (c *Client) setStorageKey() {
	if c.StorageKey != "" {
		return
	}
	c.StorageKey = strings.ReplaceAll(c.BootMAC, ":", "-")
	if !c.ByMAC && usableUUID(c.UUID) {
		c.StorageKey = c.UUID
	}
}

// expand fills in the placeholders for one client.
func (c *Client) expand(t string) (string, error) {
	if !strings.Contains(t, "{") {
		return t, nil
	}
	v := map[string]string{"{id}": c.StorageKey, "{client}": c.number(), "{name}": c.Name,
		"{mac}": strings.ReplaceAll(c.BootMAC, ":", "-")}
	if usableUUID(c.UUID) {
		v["{uuid}"] = c.UUID
	}
	if c.Inventory != nil {
		v["{serial}"] = strings.Trim(notNameRE.ReplaceAllString(c.Inventory.Serial, "-"), "-")
	}
	missing := ""
	out := placeholderRE.ReplaceAllStringFunc(t, func(p string) string {
		if v[p] == "" {
			missing = p
		}
		return v[p]
	})
	if missing != "" {
		return "", fmt.Errorf("%s has nothing to put in for %s. Use {id}, which every client has", c.Name, missing)
	}
	return out, nil
}

// ---- checks ----

var (
	iqnRE  = regexp.MustCompile(`^(iqn\.[0-9]{4}-[0-9]{2}\.[a-z0-9.:_-]+|eui\.[0-9a-f]{16}|naa\.[0-9a-f]{16,32})$`)
	nqnRE  = regexp.MustCompile(`^nqn\.[0-9]{4}-[0-9]{2}\.[A-Za-z0-9.:_-]+$`)
	cephRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,90}$`)
)

func (x *Connection) validate() error {
	x.Name = strings.TrimSpace(x.Name)
	if x.Name == "" || len(x.Name) > 60 {
		return errors.New("give the connection a name of up to 60 characters")
	}
	all := []*string{&x.Hosts, &x.Target, &x.Initiator, &x.User, &x.Pool, &x.Namespace, &x.Image}
	for _, e := range x.Exceptions {
		if e == nil {
			return errors.New("an exception is empty")
		}
		all = append(all, &e.Target, &e.Initiator, &e.User, &e.Image)
	}
	for _, s := range all {
		*s = strings.TrimSpace(*s)
		if len(*s) > 250 || strings.ContainsFunc(*s, func(r rune) bool { return r < 33 || r == 127 }) && s != &x.Hosts {
			return errors.New("a name is too long or contains spaces")
		}
		if err := checkPlaceholders(*s); err != nil {
			return err
		}
	}
	switch x.Kind {
	case proto.SANiSCSI, proto.SANNVMe:
		x.Pool, x.Namespace, x.Image = "", "", ""
		if x.Target == "" {
			return errors.New("enter the name of the target")
		}
		if x.Kind == proto.SANiSCSI {
			x.Initiator = cmp.Or(x.Initiator, defaultIQN)
		} else {
			x.Initiator, x.User = cmp.Or(x.Initiator, defaultNQN), ""
			for _, e := range x.Exceptions {
				e.User = ""
			}
		}
	case proto.SANCeph:
		x.Target, x.Initiator, x.LUN = "", "", 0
		if x.Pool == "" || x.Image == "" {
			return errors.New("enter the pool and the image")
		}
		x.User = cmp.Or(x.User, "admin")
	default:
		return errors.New("unknown kind of storage")
	}
	hosts, err := x.hosts()
	if err != nil {
		return err
	}
	if len(hosts) > 1 && x.Kind != proto.SANCeph {
		return errors.New("enter one address")
	}
	// An example shows mistakes that the placeholders hide.
	sample := &Client{ID: 100, Name: "client-100", UUID: "4c4c4544-0042-3510-8052-b4c04f4d5232", BootMAC: "52:54:00:12:34:56", Inventory: &proto.Inventory{Serial: "abc123"}}
	sample.setStorageKey()
	if _, err := x.check(sample); err != nil {
		return err
	}
	for id := range x.Exceptions {
		sample.ID = id
		if _, err := x.check(sample); err != nil {
			return fmt.Errorf("the exception for client %d: %w", id, err)
		}
	}
	return nil
}

func (x *Connection) hosts() ([]string, error) {
	var out []string
	for _, h := range strings.FieldsFunc(x.Hosts, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		host, port, err := net.SplitHostPort(h)
		if err != nil {
			host, port = h, defaultPorts[x.Kind]
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || !hostRE.MatchString(host) {
			return nil, fmt.Errorf("%q is not an address like 10.77.0.5 or nas.orch.lan:%s", h, defaultPorts[x.Kind])
		}
		out = append(out, net.JoinHostPort(host, port))
	}
	if len(out) == 0 {
		return nil, errors.New("enter the address of the NAS or SAN")
	}
	return out, nil
}

// check is disk, and makes sure that the names have the form that storage accepts.
func (x *Connection) check(c *Client) (*proto.SANDisk, error) {
	d, err := x.disk(c)
	if err != nil {
		return nil, err
	}
	switch x.Kind {
	case proto.SANiSCSI:
		if !iqnRE.MatchString(d.Target) || !iqnRE.MatchString(d.Initiator) {
			bad := d.Target
			if iqnRE.MatchString(bad) {
				bad = d.Initiator
			}
			return nil, fmt.Errorf("%s is not an iSCSI name. They look like iqn.2005-10.org.freenas.ctl:disk, in lower case", bad)
		}
		if d.LUN < 0 || d.LUN > 16383 {
			return nil, errors.New("the LUN must be between 0 and 16383")
		}
	case proto.SANNVMe:
		if !nqnRE.MatchString(d.Target) || !nqnRE.MatchString(d.Initiator) || len(d.Target) > 223 || len(d.Initiator) > 223 {
			bad := d.Target
			if nqnRE.MatchString(bad) {
				bad = d.Initiator
			}
			return nil, fmt.Errorf("%s is not an NVMe name. They look like nqn.2011-06.com.truenas:disk", bad)
		}
		if d.LUN < 1 {
			return nil, errors.New("the namespace must be 1 or more")
		}
		if d.Password != "" && !strings.HasPrefix(d.Password, "DHHC-1:") {
			return nil, errors.New("the key must start with DHHC-1:")
		}
	case proto.SANCeph:
		for _, n := range []string{d.Pool, d.Image, d.User} {
			if !cephRE.MatchString(n) {
				return nil, fmt.Errorf("%q is not a valid name in Ceph", n)
			}
		}
		if k, err := base64.StdEncoding.DecodeString(d.Password); err != nil || d.Password != "" && len(k) < 16 {
			return nil, errors.New("the key must be the one that ceph auth get-key shows, which ends in ==")
		}
		if d.Namespace != "" && !cephRE.MatchString(d.Namespace) {
			return nil, fmt.Errorf("%q is not a valid name in Ceph", d.Namespace)
		}
	}
	return d, nil
}

// disk is what a client connects to.
func (x *Connection) disk(c *Client) (*proto.SANDisk, error) {
	hosts, err := x.hosts()
	if err != nil {
		return nil, err
	}
	e := x.Exceptions[c.ID]
	if e == nil {
		e = &ConnectionException{}
	}
	d := &proto.SANDisk{Kind: x.Kind, Hosts: hosts, LUN: x.LUN}
	if e.LUN != nil {
		d.LUN = *e.LUN
	}
	for _, f := range []struct {
		to *string
		t  string
	}{{&d.Target, cmp.Or(e.Target, x.Target)}, {&d.Initiator, cmp.Or(e.Initiator, x.Initiator)}, {&d.User, cmp.Or(e.User, x.User)},
		{&d.Pool, x.Pool}, {&d.Namespace, x.Namespace}, {&d.Image, cmp.Or(e.Image, x.Image)}} {
		if *f.to, err = c.expand(f.t); err != nil {
			return nil, err
		}
	}
	d.Password = cmp.Or(e.Password, x.Password)
	if x.Kind == proto.SANNVMe {
		// Storage knows a computer by both its name and this number, so they belong together.
		d.HostID = uuidOf("orch-nvme:" + d.Initiator)
	}
	return d, nil
}

// sanKey is the same for two clients that would use the same disk.
func sanKey(d *proto.SANDisk) string {
	if d.Kind == proto.SANCeph {
		return fmt.Sprintf("ceph|%s|%s|%s|%s", d.Hosts[0], d.Pool, d.Namespace, d.Image)
	}
	return fmt.Sprintf("%s|%s|%s|%d", d.Kind, d.Hosts[0], d.Target, d.LUN)
}

func sanPlace(d *proto.SANDisk) string {
	if d.Kind == proto.SANCeph {
		p := d.Pool
		if d.Namespace != "" {
			p += "/" + d.Namespace
		}
		return p + "/" + d.Image
	}
	if d.Kind == proto.SANNVMe {
		return fmt.Sprintf("%s, namespace %d", d.Target, d.LUN)
	}
	return fmt.Sprintf("%s, LUN %d", d.Target, d.LUN)
}

// ---- web interface ----

type connectionView struct {
	Connection
	HasPassword bool             `json:"hasPassword"`
	UsedBy      []int            `json:"usedBy"`
	Preview     []connectionLine `json:"preview"`
}

// connectionLine is what a connection means for one client.
type connectionLine struct {
	Client    int    `json:"client"`
	Place     string `json:"place"`
	Initiator string `json:"initiator"`
	Error     string `json:"error"`
	Same      []int  `json:"same"` // other clients that would get the same disk
	Exception bool   `json:"exception"`
}

func (s *State) preview(x *Connection) []connectionLine {
	l := []connectionLine{}
	same := map[string][]int{}
	keys := map[int]string{}
	for _, c := range s.machines() {
		if c.ID == hostID && len(c.VMs) == 0 {
			continue
		}
		n := connectionLine{Client: c.ID, Same: []int{}, Exception: x.Exceptions[c.ID] != nil}
		d, err := x.check(c)
		if err != nil {
			n.Error = err.Error()
		} else {
			n.Place, n.Initiator = sanPlace(d), d.Initiator
			k := sanKey(d)
			keys[c.ID] = k
			same[k] = append(same[k], c.ID)
		}
		l = append(l, n)
	}
	for i := range l {
		for _, id := range same[keys[l[i].Client]] {
			if id != l[i].Client {
				l[i].Same = append(l[i].Same, id)
			}
		}
	}
	return l
}

func (s *State) connectionViews() []connectionView {
	out := []connectionView{}
	for _, x := range s.Connections {
		v := connectionView{Connection: *x, HasPassword: x.Password != "", UsedBy: []int{}, Preview: s.preview(x)}
		v.Password = ""
		v.Exceptions = map[int]*ConnectionException{}
		for id, e := range x.Exceptions {
			c := *e
			c.Password = ""
			v.Exceptions[id] = &c
		}
		for _, c := range s.machines() {
			if c.usesDisk(func(d *proto.VMDisk) bool { return d.Connection == x.ID }) {
				v.UsedBy = append(v.UsedBy, c.ID)
			}
		}
		out = append(out, v)
	}
	return out
}

// keepPasswords fills in the passwords that the web interface never gets.
func (x *Connection) keepPasswords(old *Connection) {
	if x.Password == "" && x.User == old.User && x.Hosts == old.Hosts {
		x.Password = old.Password
	}
	for id, e := range x.Exceptions {
		if o := old.Exceptions[id]; e != nil && o != nil && e.Password == "" && e.User == o.User && x.Hosts == old.Hosts {
			e.Password = o.Password
		}
	}
}

func (s *Server) connectionRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	read := func(w http.ResponseWriter, r *http.Request) *Connection {
		var in struct {
			Connection
			NoPassword bool `json:"noPassword"`
		}
		if !readJSON(w, r, &in) {
			return nil
		}
		in.ID = r.PathValue("id")
		if old := s.store.Get().connection(in.ID); old != nil && !in.NoPassword {
			in.Connection.keepPasswords(old)
		}
		if err := in.Connection.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return nil
		}
		return &in.Connection
	}
	put := func(w http.ResponseWriter, r *http.Request) {
		x := read(w, r)
		if x == nil {
			return
		}
		if !s.save(w, func(st *State) error {
			for _, o := range st.Connections {
				if o.ID != x.ID && strings.EqualFold(o.Name, x.Name) {
					return errors.New("another connection already has that name")
				}
			}
			if x.ID == "" {
				x.ID = "n" + randomHex(4)
				st.Connections = append(st.Connections, x)
				return nil
			}
			old := st.connection(x.ID)
			if old == nil {
				return errors.New("no such connection")
			}
			*old = *x
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Connection "+x.Name+" saved", nil)
		writeJSON(w, map[string]string{"id": x.ID})
	}
	mux.HandleFunc("POST /api/connections", put)
	mux.HandleFunc("PUT /api/connections/{id}", put)
	mux.HandleFunc("DELETE /api/connections/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if s.save(w, func(st *State) error {
			if err := st.placeFree(id); err != nil {
				return err
			}
			for _, c := range st.machines() {
				if c.usesDisk(func(d *proto.VMDisk) bool { return d.Connection == id }) {
					return fmt.Errorf("a VM or container of %s still uses this connection", c.who())
				}
			}
			st.Connections = slices.DeleteFunc(st.Connections, func(x *Connection) bool { return x.ID == id })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Connection removed", nil)
			writeJSON(w, ok)
		}
	})
	// What the clients would get, before anything is saved.
	mux.HandleFunc("POST /api/connections/preview", func(w http.ResponseWriter, r *http.Request) {
		if x := read(w, r); x != nil {
			writeJSON(w, s.store.Get().preview(x))
		}
	})
	mux.HandleFunc("POST /api/connections/{id}/test/{client}", func(w http.ResponseWriter, r *http.Request) {
		st := s.store.Get()
		cid, _ := strconv.Atoi(r.PathValue("client"))
		x, c := st.connection(r.PathValue("id")), st.client(cid)
		if x == nil || c == nil {
			http.NotFound(w, r)
			return
		}
		d, err := x.check(c)
		if err == nil {
			err = st.diskFree(c.ID, "", sanKey(d))
		}
		var info proto.DiskInfo
		if err == nil {
			err = s.askClient(r.Context(), cid, proto.CmdDiskTest, proto.DiskSource{Label: x.Name, SAN: d, ReadOnly: true}, 60*time.Second, &info)
		}
		s.events.add(r.Context(), cid, "Test connection "+x.Name, err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]any{"bytes": info.Bytes, "place": sanPlace(d)})
	})
}

// askClient runs a command that answers with something. Nothing is logged.
func (s *Server) askClient(ctx context.Context, id int, cmd string, in any, limit time.Duration, out any) error {
	a := s.hub.get(id)
	if a == nil {
		return errOffline
	}
	if a.mode != proto.ModeHypervisor {
		return errors.New("this client is not running the QEMU hypervisor")
	}
	ctx, cancel := context.WithTimeout(values(s.ctx, ctx), limit)
	defer cancel()
	b, err := a.ask(ctx, cmd, in)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (s *State) checkConnections() error {
	ids := map[string]bool{}
	for _, x := range s.Connections {
		if x == nil || !connectionIDRE.MatchString(x.ID) || ids[x.ID] {
			return errors.New("its list of connections is damaged")
		}
		ids[x.ID] = true
		if err := x.validate(); err != nil {
			return err
		}
	}
	return nil
}

var connectionIDRE = regexp.MustCompile(`^n[0-9a-f]{8}$`)

// dropExceptions forgets what was set for a client that is deleted.
func (s *State) dropExceptions(id int) {
	for _, c := range s.machines() { // a VM that was kept elsewhere still goes by this client's names
		for _, v := range c.VMs {
			for _, n := range v.SANNames {
				if n.ID == id && c.ID != id {
					return
				}
			}
		}
	}
	for _, x := range s.Connections {
		maps.DeleteFunc(x.Exceptions, func(k int, _ *ConnectionException) bool { return k == id })
	}
}
