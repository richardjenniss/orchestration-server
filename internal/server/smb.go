package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Storages on this server are mounted read-only and clients read them over NFS
// or HTTP. For the time of a backup, the one it goes to is made writable and
// shared with Samba, which works with every file system a USB drive may have.
// A restore gets the same share, but read-only.

const smbUser = "orchbackup" // made by the image build

type smbShares struct {
	mu   sync.Mutex
	open map[shareKey]shareUse
	own  shareUse        // by a job of the server itself, without Samba
	held map[string]bool // drives whose folders wait for a backup
	host hostSMB         // folders that the server shares from its own drives
}

// shareKey tells what a share is for: a backup or restore of a client, or with
// a storage its VM, which can write to several.
type shareKey struct {
	client  int
	storage string
}

type shareUse struct {
	id    string // of the storage
	write bool   // for a backup. A restore only reads
}

func smbPassword(secret []byte) string {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte("samba"))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func smbConfig(c Settings, base string, ids, writable []string) string {
	p, err := netip.ParsePrefix(c.Address)
	if err != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Written by the orchestration server. Do not edit: it is regenerated.
[global]
	server role = standalone server
	interfaces = %s
	bind interfaces only = yes
	disable netbios = yes
	smb ports = 445
	server min protocol = SMB3
	map to guest = never
	load printers = no
	printing = bsd
	printcap name = /dev/null
	disable spoolss = yes
	log level = 0
`, p)
	for _, id := range ids {
		ro := "yes"
		if slices.Contains(writable, id) {
			ro = "no"
		}
		fmt.Fprintf(&b, "\n[%s]\n\tpath = %s\n\tread only = %s\n\tvalid users = %s\n\tforce user = root\n", id, filepath.Join(base, id), ro, smbUser)
	}
	return b.String()
}

// openShare lets a client use a storage of this server.
func (s *Server) openShare(client int, id string, write bool) (*proto.ISOSource, error) {
	st := s.store.Get()
	if l := s.storage.Live(id); !l.Online {
		return nil, fmt.Errorf("the storage is not available: %s", l.Error)
	}
	if client == hostID {
		return s.openOwn(id, write)
	}
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	before := s.shares.uses()
	s.shares.open[shareKey{client: client}] = shareUse{id, write}
	if err := s.applyShares(st, before); err != nil {
		tried := s.shares.uses()
		delete(s.shares.open, shareKey{client: client})
		s.applyShares(st, tried)
		return nil, err
	}
	return &proto.ISOSource{Kind: "cifs", Server: st.Settings.IP(), Share: id, User: smbUser, Password: smbPassword(st.Secret)}, nil
}

// openOwn lets a job of the server itself use one of its storages.
func (s *Server) openOwn(id string, write bool) (*proto.ISOSource, error) {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	if old := s.shares.own; old.id != "" {
		return nil, errWriting
	}
	if x := s.store.Get().storage(id); write && x != nil {
		if err := s.storage.hold(x); err != nil {
			return nil, err
		}
	}
	s.shares.own = shareUse{id, write}
	return &proto.ISOSource{Kind: proto.SourceLocal, Path: filepath.Join(s.cfg.StorageDir, id)}, nil
}

var errWriting = errors.New("this storage is in use for an upload, a backup, a restore or a running VM. Wait for it or end it first")

func (s *Server) shareOpen(id string) bool {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	return id != "" && (slices.Contains(s.shares.uses().ids(), id) || s.shares.own.id == id || s.storage.held(id))
}

func (s *Server) reopenShare(client int, id string, write bool) {
	if client == hostID {
		return // its jobs end with this program
	}
	s.shares.mu.Lock()
	known := s.shares.open[shareKey{client: client}] == shareUse{id, write}
	s.shares.mu.Unlock()
	if !known {
		if _, err := s.openShare(client, id, write); err != nil {
			s.events.add(s.ctx, client, "Open the backup storage again", err)
		}
	}
}

func (s *Server) closeShare(client int) {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	if old := s.shares.own; client == hostID {
		s.shares.own = shareUse{}
		if x := s.store.Get().storage(old.id); x != nil && old.write {
			if err := s.storage.release(x); err != nil {
				s.events.add(s.ctx, 0, "Close the backup storage", err)
			}
		}
		s.storage.Kick()
		return
	}
	if _, ok := s.shares.open[shareKey{client: client}]; !ok {
		return
	}
	before := s.shares.uses()
	delete(s.shares.open, shareKey{client: client})
	if err := s.applyShares(s.store.Get(), before); err != nil {
		s.events.add(s.ctx, 0, "Close the backup storage", err)
	}
	s.storage.Kick() // shows the new free space
}

// adopt remembers a share that was opened before this program restarted.
func (x *smbShares) adopt(g *storageManager, client int, id string, write bool) {
	if client == hostID {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.open[shareKey{client: client}].id == "" {
		if write && !slices.Contains(x.uses().writable(), id) {
			g.adopt(id)
		}
		x.open[shareKey{client: client}] = shareUse{id, write}
	}
}

// shareUses is what is shared at one moment.
type shareUses []shareUse

func (x *smbShares) uses() shareUses { return slices.Collect(maps.Values(x.open)) }

func (l shareUses) ids() []string {
	var out []string
	for _, u := range l {
		out = append(out, u.id)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (l shareUses) writable() []string {
	return shareUses(slices.DeleteFunc(slices.Clone(l), func(u shareUse) bool { return !u.write })).ids()
}

func (s *Server) applyShares(st *State, was shareUses) error {
	uses := s.shares.uses()
	now, before := uses.ids(), was.ids()
	rw, rwBefore := uses.writable(), was.writable()
	for _, id := range rw {
		if x := st.storage(id); x != nil && !slices.Contains(rwBefore, id) {
			if err := s.storage.hold(x); err != nil {
				return err
			}
		}
	}
	if len(now) > 0 && len(before) == 0 && !s.sys.Dev {
		pw := smbPassword(st.Secret)
		cmd := exec.Command("smbpasswd", "-s", "-a", smbUser)
		cmd.Stdin = strings.NewReader(pw + "\n" + pw + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("smbpasswd: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := s.writeSamba(s.ctx, st, uses, s.shares.host); err != nil {
		return err
	}
	for _, id := range before {
		if !slices.Contains(now, id) {
			s.sys.run("smbcontrol", "smbd", "close-share", id)
		}
	}
	for _, id := range rwBefore {
		if !slices.Contains(rw, id) {
			if x := st.storage(id); x != nil {
				if err := s.storage.release(x); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
