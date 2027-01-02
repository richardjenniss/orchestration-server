package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net"
	"net/http"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Folders and whole drives of a machine that other computers can use over the
// network. The machine itself does the work, see internal/agent/share.go. Clients
// share only while they run the hypervisor.

// Share is saved with the client whose drive it is, or with State.Host.
type Share struct {
	proto.Share
	DriveName string `json:"driveName"` // for people, also when the drive is gone
}

// shareView is what the web interface shows. The password is in it, because
// whoever connects has to enter it there.
type shareView struct {
	Share
	Login string `json:"login,omitempty"` // NVMe: the name that the other computer must have
}

const (
	maxShares     = 30
	firstNVMePort = 4430 // 4420 is for the disks of VMs on this server
	firstNBDPort  = 10809
)

var (
	shareNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	shareUserRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)
	sharePassRE = regexp.MustCompile(`^[\x21-\x7e]{8,64}$`)
	// Names that Samba or this server use themselves.
	shareTaken = regexp.MustCompile(`(?i)^(global|homes|printers|print|ipc|admin|s[0-9a-f]{8})$`)
)

func (c *Client) share(id string) *Share {
	for _, x := range c.Shares {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (c *Client) shareViews() []shareView {
	out := []shareView{}
	for _, x := range c.Shares {
		v := shareView{Share: *x}
		if x.Via == proto.SANNVMe && x.User != "" {
			v.Login = x.Target + ":host"
		}
		out = append(out, v)
	}
	return out
}

// shared says that a drive is shared, or "".
func (c *Client) shared(drive string) *Share {
	for _, x := range c.Shares {
		if x.Drive == drive {
			return x
		}
	}
	return nil
}

// nvmeSecret is a key in the form that NVMe hosts and targets exchange.
func nvmeSecret() string {
	b := make([]byte, 32, 36)
	rand.Read(b)
	return "DHHC-1:00:" + base64.StdEncoding.EncodeToString(binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(b))) + ":"
}

// shareRequest is what the administrator fills in.
type shareRequest struct {
	ID        string   `json:"id"` // of the one to change, empty for a new one
	Name      string   `json:"name"`
	Drive     string   `json:"drive"`
	What      string   `json:"what"`
	Write     bool     `json:"write"`
	Auth      bool     `json:"auth"` // it needs a password
	User      string   `json:"user"`
	Password  string   `json:"password"` // empty: keep it, or make one
	Allow     []string `json:"allow"`
	Partition string   `json:"partition"`
	Folder    string   `json:"folder"`
	SMB       bool     `json:"smb"`
	NFS       bool     `json:"nfs"`
	Via       string   `json:"via"`
}

// plan checks a request and returns what to save.
func (in *shareRequest) plan(st *State, c *Client) (*Share, error) {
	d := c.disk(in.Drive)
	old := c.share(in.ID)
	switch {
	case in.ID != "" && old == nil:
		return nil, errors.New("that share is not there any more")
	case d == nil:
		return nil, errors.New("that drive is not in this machine any more. Refresh the hardware")
	case d.BootDrive && c.ID != hostID:
		return nil, errors.New("the client starts from this drive")
	case old == nil && len(c.Shares) >= maxShares:
		return nil, errors.New("there are too many shares on this machine")
	}
	x := &Share{Share: proto.Share{ID: in.ID, Name: strings.TrimSpace(in.Name), Drive: in.Drive, What: in.What, Write: in.Write}, DriveName: diskName(*d)}
	if x.ID == "" {
		x.ID = "h" + randomHex(4)
	}
	for _, o := range c.Shares {
		if o.ID == x.ID {
			continue
		}
		if o.Drive == x.Drive && (o.What == proto.ShareDrive || x.What == proto.ShareDrive) {
			if o.What == proto.ShareDrive {
				return nil, errors.New("the whole drive is shared already. Its files can't be shared at the same time, because both sides would change them without knowing of each other")
			}
			return nil, fmt.Errorf("the folder %s on this drive is shared already. Stop sharing it before you share the whole drive", o.Name)
		}
		if x.What == proto.ShareFiles && strings.EqualFold(o.Name, x.Name) {
			return nil, errors.New("another share of this machine has that name")
		}
	}
	for _, a := range in.Allow {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		if p, err := netip.ParsePrefix(a); err == nil && p.Addr().Is4() {
			a = p.Masked().String()
		} else if ip, err := netip.ParseAddr(a); err != nil || !ip.Is4() {
			return nil, fmt.Errorf("%q is not an address like 10.77.0.5 or a network like 10.77.0.0/24", clip(a, 60))
		}
		if !slices.Contains(x.Allow, a) {
			x.Allow = append(x.Allow, a)
		}
	}
	if len(x.Allow) > 50 {
		return nil, errors.New("there are too many addresses")
	}
	needsAllow := func(what string) error {
		if len(x.Allow) == 0 {
			return fmt.Errorf("%s has no password, so enter the addresses that may use it", what)
		}
		return nil
	}
	user := func(known string) error {
		if !in.Auth {
			return nil
		}
		if x.User, x.Password = known, in.Password; x.User == "" {
			x.User = strings.ToLower(strings.TrimSpace(in.User))
		}
		if !shareUserRE.MatchString(x.User) {
			return errors.New("the user can have up to 20 small letters, digits and dashes, and starts with a letter")
		}
		if x.Password == "" && old != nil && old.User == x.User {
			x.Password = old.Password
		}
		if x.Password == "" {
			for _, o := range c.Shares { // one person, one password
				if o.User == x.User && o.SMB {
					x.Password = o.Password
				}
			}
		}
		if x.Password == "" {
			x.Password = newSecret()
		}
		if !sharePassRE.MatchString(x.Password) {
			return errors.New("the password needs 8 to 64 letters, digits or signs, without spaces")
		}
		return nil
	}
	switch x.What {
	case proto.ShareFiles:
		x.SMB, x.NFS = in.SMB, in.NFS
		if !x.SMB && !x.NFS {
			return nil, errors.New("choose Windows share, NFS or both")
		}
		if !shareNameRE.MatchString(x.Name) || shareTaken.MatchString(x.Name) {
			return nil, errors.New("the name can have up to 32 letters, digits, dashes and underscores, and some names are taken")
		}
		i := slices.IndexFunc(d.Partitions, func(p proto.Partition) bool { return p.Path == in.Partition })
		if i < 0 {
			return nil, errors.New("choose a partition of the drive")
		}
		p := d.Partitions[i]
		if p.FSType == "BitLocker" && !p.BitLocker.ClearKey && st.bitLockerKey(p) == nil {
			return nil, errors.New("this partition is encrypted with BitLocker. Save its recovery key first")
		}
		if x.Partition = p.Path; len(d.Partitions) > 1 {
			x.DriveName += ", " + p.Name
		}
		if x.Folder = strings.Trim(path.Clean("/"+strings.ReplaceAll(in.Folder, `\`, "/")), "/"); len(x.Folder) > 500 || strings.ContainsAny(x.Folder, "\r\n\x00%") {
			return nil, errors.New("the folder is not valid")
		}
		if x.NFS {
			if p.FSType == "exfat" {
				return nil, errors.New("exFAT can't be shared over NFS. Use the Windows share")
			}
			if err := needsAllow("NFS"); err != nil {
				return nil, err
			}
		} else {
			x.Allow = nil
		}
		if x.SMB {
			if err := user(""); err != nil {
				return nil, err
			}
			for _, o := range c.Shares {
				if o.ID != x.ID && o.SMB && o.User == x.User && x.User != "" && o.Password != x.Password {
					return nil, fmt.Errorf("the user %s has another password for the share %s. Use the same one, or another user", x.User, o.Name)
				}
			}
		}
	case proto.ShareDrive:
		x.Name, x.Via = "", in.Via
		ports := func(first int) int {
			for p := first; ; p++ {
				if !slices.ContainsFunc(c.Shares, func(o *Share) bool { return o.ID != x.ID && o.Port == p }) {
					return p
				}
			}
		}
		switch x.Via {
		case proto.SANiSCSI:
			x.Allow, x.Target = nil, "iqn.2026-12.lan.orch:share-"+x.ID[1:]
			if err := user("orch"); err != nil {
				return nil, err
			}
			if n := len(x.Password); x.User != "" && (n < 12 || n > 16) {
				return nil, errors.New("for iSCSI, Windows needs a password of 12 to 16 characters")
			}
		case proto.SANNVMe:
			x.Allow, x.Target, x.Port = nil, "nqn.2026-12.lan.orch:share-"+x.ID[1:], ports(firstNVMePort)
			if in.Auth {
				x.User, x.Password = "orch", ""
				if old != nil && strings.HasPrefix(old.Password, "DHHC-1:") {
					x.Password = old.Password
				}
				if x.Password == "" {
					x.Password = nvmeSecret()
				}
			}
		case proto.ShareNBD:
			x.Target, x.Port = "drive", ports(firstNBDPort)
			if err := needsAllow("NBD"); err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("choose how to share the drive")
		}
	default:
		return nil, errors.New("choose files or the whole drive")
	}
	return x, nil
}

// checkHostShare keeps the server's own files off the network.
func (s *Server) checkHostShare(st *State, x *Share) error {
	if x.What == proto.ShareDrive {
		return s.hostDriveFree(x.Drive, driveShare)
	}
	d, p := st.Host.partition(x.Partition)
	if d == nil {
		return errors.New("that drive is not in the server any more")
	}
	if h := s.hostDrive(d.Name); h == nil || h.Blocked != "" {
		return errors.New("this drive belongs to the server")
	} else if i := slices.IndexFunc(h.Parts, func(y ServerPart) bool { return y.Device == p.Name }); i < 0 || h.Parts[i].System || h.Parts[i].PoolID != "" || h.System && h.Parts[i].StorageID == "" {
		return errors.New("the files of this partition belong to the server")
	}
	return nil
}

// sharesFor is what a machine gets to share, with the keys it needs for that.
func (s *State) sharesFor(c *Client) []proto.Share {
	out := []proto.Share{}
	for _, x := range c.Shares {
		y := x.Share
		if _, p := c.partition(y.Partition); p != nil && p.FSType == "BitLocker" {
			if k := s.bitLockerKey(*p); k != nil {
				y.Keys = []string{k.Key}
			}
		}
		out = append(out, y)
	}
	return out
}

// sendShares makes a machine share what is saved for it.
func (s *Server) sendShares(ctx context.Context, id int, what string) error {
	st := s.store.Get()
	c, a := st.client(id), s.hub.get(id)
	if c == nil || a == nil || a.mode != proto.ModeHypervisor {
		return errOffline
	}
	l := st.sharesFor(c)
	if id == hostID {
		s.shares.mu.Lock()
		l = slices.DeleteFunc(l, func(x proto.Share) bool { return s.shares.held[x.Drive] })
		s.shares.mu.Unlock()
	}
	if what != "" {
		return s.command(ctx, id, what, proto.CmdShares, l, 2*time.Minute)
	}
	// On every connection, so this is worth a line only when it fails.
	ctx, cancel := context.WithTimeout(values(s.ctx, ctx), 2*time.Minute)
	defer cancel()
	err := a.call(ctx, proto.CmdShares, l)
	if err != nil && len(l) > 0 {
		s.events.add(ctx, id, "Share drives over the network", err)
	}
	return err
}

// oldShares ends what a client still shares although it was deleted here while
// the client was not connected.
func (s *Server) oldShares(id int, l []proto.ShareStatus) {
	c := s.store.Get().client(id)
	if c != nil && slices.ContainsFunc(l, func(x proto.ShareStatus) bool { return c.share(x.ID) == nil }) {
		go s.sendShares(s.ctx, id, "")
	}
}

// shareUsers are the computers that are connected to a share now, or with an
// empty id to any share.
func (a *agentConn) shareUsers(id string) []proto.ShareUser {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []proto.ShareUser
	if a.status != nil {
		for _, x := range a.status.Shares {
			if id == "" || x.ID == id {
				out = append(out, x.Users...)
			}
		}
	}
	return out
}

func (s *Server) saveShare(ctx context.Context, id int, in *shareRequest) (*Share, error) {
	a := s.hub.get(id)
	switch {
	case a == nil && s.windowsOnline(id):
		return nil, fmt.Errorf("%s runs on this PC now. Its drives can be shared only while it runs the hypervisor", s.runs(id))
	case a == nil:
		return nil, errOffline
	case a.mode != proto.ModeHypervisor:
		return nil, errors.New("this client is not running the QEMU hypervisor, which shares its drives")
	}
	st := s.store.Get()
	x, err := in.plan(st, st.client(id))
	if err != nil {
		return nil, err
	}
	if id == hostID {
		if err := s.checkHostShare(st, x); err != nil {
			return nil, err
		}
	}
	if err := s.drivesBusy(id, []string{x.Drive}); err != nil {
		return nil, err
	}
	var before *Share
	put := func(y *Share) error {
		err := s.store.Update(func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			i := slices.IndexFunc(c.Shares, func(o *Share) bool { return o.ID == x.ID })
			switch {
			case i >= 0 && y == nil:
				c.Shares = slices.Delete(c.Shares, i, i+1)
			case i >= 0:
				before, c.Shares[i] = c.Shares[i], y
			case y != nil:
				c.Shares = append(c.Shares, y)
			}
			return nil
		})
		s.changed()
		return err
	}
	if err := put(x); err != nil {
		return nil, err
	}
	err = s.sendShares(ctx, id, "Share "+x.title())
	if err == nil {
		for _, y := range s.shareStates(id) { // changed ones report it only here
			if y.ID == x.ID && y.State == proto.ShareFailed {
				err = errors.New(y.Error)
			}
		}
	}
	if err != nil {
		old := before
		put(old)
		s.sendShares(ctx, id, "")
		return nil, err
	}
	return x, nil
}

func (s *Server) shareStates(id int) []proto.ShareStatus {
	a := s.hub.get(id)
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status == nil {
		return nil
	}
	return a.status.Shares
}

func (x *Share) title() string {
	if x.What == proto.ShareFiles {
		return "folder " + x.Name + " on " + x.DriveName
	}
	return "drive " + x.DriveName + " over " + map[string]string{proto.SANiSCSI: "iSCSI", proto.SANNVMe: "NVMe", proto.ShareNBD: "NBD"}[x.Via]
}

// storageOfShare makes a storage of this server from a folder that a client shares.
func (s *Server) storageOfShare(id int, share, use string) (*Storage, error) {
	st := s.store.Get()
	c := st.client(id)
	x := c.share(share)
	if x == nil || x.What != proto.ShareFiles || id == hostID {
		return nil, errors.New("only shared folders of a client can be used as a storage")
	}
	if use != UseFiles && !x.Write {
		return nil, errors.New("this folder can only be read. Allow writing first, or use it only for ISO files")
	}
	host := c.LastIP
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	// The name stays when the client gets another address.
	if name := c.Name + "." + st.Settings.Domain; hostRE.MatchString(name) {
		if l, err := net.DefaultResolver.LookupHost(ctx, name); err == nil && slices.Contains(l, c.LastIP) {
			host = name
		}
	}
	y := &Storage{Name: clip(x.Name+" on "+c.Name, 60), Kind: "cifs", Server: host, Share: x.Name, User: x.User, Password: x.Password, Use: use}
	if !x.SMB {
		y.Kind, y.Share, y.User, y.Password = "nfs", proto.ShareDir+"/"+x.Name, "", ""
		if !allowedBy(x.Allow, st.Settings.IP()) {
			return nil, fmt.Errorf("the share does not allow this server. Add its address %s first", st.Settings.IP())
		}
	}
	if err := y.validate(); err != nil {
		return nil, err
	}
	return y, s.addStorage(y)
}

func allowedBy(l []string, ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && slices.ContainsFunc(l, func(x string) bool {
		if p, err := netip.ParsePrefix(x); err == nil {
			return p.Contains(a)
		}
		return x == ip
	})
}

func (s *Server) shareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/clients/{id}/shares", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in shareRequest
		if !readJSON(w, r, &in) {
			return
		}
		x, err := s.saveShare(r.Context(), id, &in)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": x.ID})
	})
	mux.HandleFunc("DELETE /api/clients/{id}/shares/{share}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		x := s.store.Get().client(id).share(r.PathValue("share"))
		if x == nil {
			httpError(w, http.StatusNotFound, errors.New("that share is not there any more"))
			return
		}
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			c.Shares = slices.DeleteFunc(c.Shares, func(o *Share) bool { return o.ID == x.ID })
			return nil
		}) {
			return
		}
		if s.hub.get(id) == nil {
			s.events.add(r.Context(), id, "Stop sharing "+x.title(), nil)
		} else if err := s.sendShares(r.Context(), id, "Stop sharing "+x.title()); err != nil {
			httpError(w, http.StatusConflict, fmt.Errorf("the client did not stop sharing it: %w", err))
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/clients/{id}/shares/{share}/storage", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in struct {
			Use string `json:"use"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		x, err := s.storageOfShare(id, r.PathValue("share"), in.Use)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.events.add(r.Context(), 0, "Storage "+x.Name+" added", nil)
		writeJSON(w, map[string]string{"id": x.ID})
	})
}

// ---- Samba on the server ----

// hostSMB is what the server's own shares add to its Samba.
type hostSMB struct {
	sections string
	guests   bool
}

// hostSamba is called when the folders that the server shares have changed.
func (s *Server) hostSamba(ctx context.Context, sections string, guests bool, closed []string) error {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	was := s.shares.host
	s.shares.host = hostSMB{sections, guests}
	if err := s.writeSamba(ctx, s.store.Get(), s.shares.uses(), was); err != nil {
		return err
	}
	for _, n := range closed {
		s.sys.with(ctx).run("smbcontrol", "smbd", "close-share", n)
	}
	return nil
}

// writeSamba writes the configuration, and starts or stops Samba. was is what the
// server shared before.
func (s *Server) writeSamba(ctx context.Context, st *State, uses shareUses, was hostSMB) error {
	sys := s.sys.with(ctx)
	conf := smbConfig(st.Settings, s.cfg.StorageDir, uses.ids(), uses.writable())
	h := s.shares.host
	if h.sections != "" {
		// Shared folders are for computers on all networks of the server.
		conf = bindRE.ReplaceAllString(conf, "")
		conf = strings.Replace(conf, "\tmap to guest = never\n", agent.SMBGlobals(h.guests), 1) + h.sections
	}
	if _, err := sys.put("/etc/samba/smb.conf", conf, 0o644); err != nil {
		return err
	}
	_, err := sys.run("systemctl", "is-active", "--quiet", "smbd")
	switch {
	case len(uses) == 0 && h.sections == "":
		sys.run("systemctl", "stop", "smbd")
	case err != nil || (was.sections == "") != (h.sections == ""): // the addresses it listens on change only at a start
		if _, err := sys.run("systemctl", "restart", "smbd"); err != nil {
			return err
		}
	default:
		sys.run("smbcontrol", "smbd", "reload-config")
	}
	return nil
}

var bindRE = regexp.MustCompile(`(?m)^\t(bind )?interfaces.*\n`)
