package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// SAN is how a client exports its drives when it runs as iSCSI storage.
type SAN struct {
	Drives   []string `json:"drives"` // Disk.Path. Only what the administrator confirmed
	ReadOnly bool     `json:"readOnly"`
	Shared   bool     `json:"shared"`
	Auth     bool     `json:"auth"`
	User     string   `json:"user"`
	Password string   `json:"password"`
}

var notIQN = regexp.MustCompile(`[^a-z0-9.-]+`)

// iqn names a drive's target. It must stay the same, so the client's name is not in it.
func iqn(id int, path string) string {
	slug := strings.Trim(notIQN.ReplaceAllString(strings.ToLower(path[strings.LastIndex(path, "/")+1:]), "-"), "-.")
	if len(slug) > 120 {
		slug = slug[:120]
	}
	return fmt.Sprintf("iqn.2026-12.lan.orch:client-%d:%s", id, slug)
}

// newSecret has 16 characters, the most that Windows accepts. None look alike.
func newSecret() string {
	const letters = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 16)
	rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

func (c *Client) sanConfig() *proto.SANConfig {
	out := &proto.SANConfig{Targets: []proto.SANTarget{}}
	if c.SAN == nil {
		return out
	}
	out.ReadOnly, out.Shared = c.SAN.ReadOnly, c.SAN.Shared
	if c.SAN.Auth {
		out.User, out.Password = c.SAN.User, c.SAN.Password
	}
	for _, p := range c.SAN.Drives {
		t := proto.SANTarget{IQN: iqn(c.ID, p), Disk: p}
		if d := c.disk(p); d != nil {
			t.Name = strings.TrimSpace(unsafeText.ReplaceAllString(d.Model, " "))
		}
		out.Targets = append(out.Targets, t)
	}
	return out
}

func (s *Server) applySAN(ctx context.Context, id int) error {
	c := s.store.Get().client(id)
	if c == nil {
		return errors.New("no such client")
	}
	return s.command(ctx, id, "Export drives over iSCSI", proto.CmdSAN, c.sanConfig(), 60*time.Second)
}

// handleSAN saves what to export. A client that runs as storage follows at once.
func (s *Server) handleSAN(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Drives      []string `json:"drives"`
		ReadOnly    bool     `json:"readOnly"`
		Shared      bool     `json:"shared"`
		Auth        bool     `json:"auth"`
		NewPassword bool     `json:"newPassword"`
		Force       bool     `json:"force"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	a := s.hub.get(id)
	live := a != nil && a.mode == proto.ModeStorage
	if live && !in.Force {
		if err := s.busy(id); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
	}
	if !s.save(w, func(st *State) error {
		c := st.client(id)
		if c == nil || c.Inventory == nil {
			return errors.New("this client has no hardware inventory yet")
		}
		if len(in.Drives) == 0 {
			return errors.New("choose at least one drive")
		}
		names := map[string]bool{}
		for _, p := range in.Drives {
			d := c.disk(p)
			// A drive that is already on the list may be missing for now.
			if d == nil && (c.SAN == nil || !slices.Contains(c.SAN.Drives, p)) {
				return errors.New("one of the drives is not in this client any more. Refresh the hardware")
			}
			if d != nil && d.BootDrive {
				return errors.New("the client's iPXE drive can't be exported")
			}
			if n := iqn(id, p); names[n] {
				return errors.New("a drive is listed twice")
			} else {
				names[n] = true
			}
		}
		n := &SAN{Drives: in.Drives, ReadOnly: in.ReadOnly, Shared: in.Shared, Auth: in.Auth, User: "orch", Password: newSecret()}
		if c.SAN != nil && !in.NewPassword {
			n.Password = c.SAN.Password
		}
		c.SAN = n
		return nil
	}) {
		return
	}
	s.events.add(r.Context(), id, "iSCSI settings saved", nil)
	if live {
		if err := s.applySAN(r.Context(), id); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// sanTarget is one exported drive as the web interface shows it.
type sanTarget struct {
	IQN  string `json:"iqn"`
	Disk string `json:"disk"`
	Name string `json:"name"`
}

func (c *Client) sanTargets() []sanTarget {
	l := []sanTarget{}
	if c.SAN != nil {
		for _, p := range c.SAN.Drives {
			t := sanTarget{IQN: iqn(c.ID, p), Disk: p, Name: p}
			if d := c.disk(p); d != nil {
				t.Name = driveName(d)
			}
			l = append(l, t)
		}
	}
	return l
}
