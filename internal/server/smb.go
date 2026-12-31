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

const smbUser = "orchbackup" // made by the image build

type smbShares struct {
	mu   sync.Mutex
	open map[int]string // client id to storage id
}

func smbPassword(secret []byte) string {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte("samba"))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func smbConfig(c Settings, base string, ids []string) string {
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
		fmt.Fprintf(&b, "\n[%s]\n\tpath = %s\n\tread only = no\n\tvalid users = %s\n\tforce user = root\n", id, filepath.Join(base, id), smbUser)
	}
	return b.String()
}

// openShare lets a client write to a storage of this server.
func (s *Server) openShare(client int, id string) (*proto.ISOSource, error) {
	st := s.store.Get()
	if l := s.storage.Live(id); !l.Online {
		return nil, fmt.Errorf("the storage is not available: %s", l.Error)
	}
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	before := s.shares.ids()
	s.shares.open[client] = id
	if err := s.applyShares(st, before); err != nil {
		delete(s.shares.open, client)
		s.applyShares(st, []string{id})
		return nil, err
	}
	return &proto.ISOSource{Kind: "cifs", Server: st.Settings.IP(), Share: id, User: smbUser, Password: smbPassword(st.Secret)}, nil
}

var errWriting = errors.New("a client is writing a backup to this storage. Wait for it or cancel it first")

func (s *Server) shareOpen(id string) bool {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	return id != "" && slices.Contains(s.shares.ids(), id)
}

func (s *Server) reopenShare(client int, id string) {
	s.shares.mu.Lock()
	known := s.shares.open[client] == id
	s.shares.mu.Unlock()
	if !known {
		if _, err := s.openShare(client, id); err != nil {
			s.events.add(client, "Open the backup storage again", err)
		}
	}
}

func (s *Server) closeShare(client int) {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	if _, ok := s.shares.open[client]; !ok {
		return
	}
	before := s.shares.ids()
	delete(s.shares.open, client)
	if err := s.applyShares(s.store.Get(), before); err != nil {
		s.events.add(0, "Close the backup storage", err)
	}
	s.storage.Kick() // shows the new free space
}

// adopt remembers a share that was opened before this program restarted.
func (x *smbShares) adopt(client int, id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.open[client] == "" {
		x.open[client] = id
	}
}

func (x *smbShares) ids() []string {
	return slices.Compact(slices.Sorted(maps.Values(x.open)))
}

func (s *Server) applyShares(st *State, before []string) error {
	now := s.shares.ids()
	for _, id := range now {
		if !slices.Contains(before, id) {
			if _, err := s.sys.run("mount", "-o", "remount,rw", filepath.Join(s.cfg.StorageDir, id)); err != nil {
				return errors.New("this server can't write to the storage. If the drive came from a Windows machine, shut that down fully and try again")
			}
		}
	}
	if _, err := s.sys.put("/etc/samba/smb.conf", smbConfig(st.Settings, s.cfg.StorageDir, now), 0o644); err != nil {
		return err
	}
	if len(now) == 0 {
		s.sys.run("systemctl", "stop", "smbd")
	} else if len(before) == 0 {
		if !s.sys.Dev {
			pw := smbPassword(st.Secret)
			cmd := exec.Command("smbpasswd", "-s", "-a", smbUser)
			cmd.Stdin = strings.NewReader(pw + "\n" + pw + "\n")
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("smbpasswd: %v: %s", err, strings.TrimSpace(string(out)))
			}
		}
		if _, err := s.sys.run("systemctl", "restart", "smbd"); err != nil {
			return err
		}
	} else {
		s.sys.run("smbcontrol", "smbd", "reload-config")
	}
	for _, id := range before {
		if !slices.Contains(now, id) {
			dir := filepath.Join(s.cfg.StorageDir, id)
			s.sys.run("smbcontrol", "smbd", "close-share", id)
			s.sys.run("sync", "-f", dir)
			if _, err := s.sys.run("mount", "-o", "remount,ro", dir); err != nil {
				return err
			}
		}
	}
	return nil
}
