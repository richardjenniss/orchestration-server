package server

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// BitLockerKey is the recovery key of one encrypted partition. It belongs to
// the drive, so it is found again when the drive moves to another client.
type BitLockerKey struct {
	KeyIDs []string  `json:"keyIds"` // of all recovery keys of that partition when it was saved
	Key    string    `json:"key"`
	Drive  string    `json:"drive"`  // for people
	Client int       `json:"client"` // where it was entered
	At     time.Time `json:"at"`
}

// BitLockerKeyView is what the web interface gets without asking for the key.
type BitLockerKeyView struct {
	KeyIDs []string  `json:"keyIds"`
	Drive  string    `json:"drive"`
	At     time.Time `json:"at"`
	Here   bool      `json:"here"` // the drive is in this client now
}

var (
	keyIDRE    = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	notDigitRE = regexp.MustCompile(`[\s-]+`)
	digits48RE = regexp.MustCompile(`^[0-9]{48}$`)
)

// parseRecoveryKey accepts the 48 digits with or without dashes and spaces.
// Each group of six is a multiple of 11 and stands for 16 bits, which shows
// most typing errors.
func parseRecoveryKey(s string) (string, error) {
	d := notDigitRE.ReplaceAllString(s, "")
	if !digits48RE.MatchString(d) {
		return "", errors.New("a recovery key has 48 digits, in eight groups of six")
	}
	var g []string
	for i := 0; i < 48; i += 6 {
		n, _ := strconv.Atoi(d[i : i+6])
		if n%11 != 0 || n/11 > 0xffff {
			return "", errors.New("group " + strconv.Itoa(i/6+1) + " of the recovery key has a typing error")
		}
		g = append(g, d[i:i+6])
	}
	return strings.Join(g, "-"), nil
}

func (k *BitLockerKey) opens(p proto.Partition) bool {
	return p.BitLocker != nil && slices.ContainsFunc(p.BitLocker.KeyIDs, func(id string) bool { return slices.Contains(k.KeyIDs, id) })
}

// bitLockerKey returns the saved recovery key of a partition, or nil.
func (s *State) bitLockerKey(p proto.Partition) *BitLockerKey {
	for _, k := range s.BitLocker {
		if k.opens(p) {
			return k
		}
	}
	return nil
}

// has reports whether the partition that k opens is in the client.
func (c *Client) has(k *BitLockerKey) bool {
	return c.Inventory != nil && slices.ContainsFunc(c.Inventory.Disks, func(d proto.Disk) bool {
		return slices.ContainsFunc(d.Partitions, k.opens)
	})
}

func (s *State) bitLockerKeys(c *Client) []BitLockerKeyView {
	out := []BitLockerKeyView{}
	for _, k := range s.BitLocker {
		if here := c.has(k); here || k.Client == c.ID {
			out = append(out, BitLockerKeyView{KeyIDs: k.KeyIDs, Drive: k.Drive, At: k.At, Here: here})
		}
	}
	return out
}

// dropBitLockerKeys removes the keys of a client that is about to be deleted,
// except those of drives that are in another client by now.
func (s *State) dropBitLockerKeys(id int) {
	c := s.client(id)
	s.BitLocker = slices.DeleteFunc(s.BitLocker, func(k *BitLockerKey) bool {
		return (k.Client == id || c.has(k)) && !slices.ContainsFunc(s.Clients, func(x *Client) bool { return x.ID != id && x.has(k) })
	})
}

// keepBitLockerKeys takes over the keys that old has and s lacks. A backup
// without a password doesn't contain them, and restoring it must not lose them.
func (s *State) keepBitLockerKeys(old *State) {
	for _, k := range old.BitLocker {
		if !slices.ContainsFunc(s.BitLocker, func(x *BitLockerKey) bool { return overlap(x.KeyIDs, k.KeyIDs) }) {
			s.BitLocker = append(s.BitLocker, k)
		}
	}
}

func (s *Server) bitLockerRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}

	mux.HandleFunc("PUT /api/clients/{id}/bitlocker", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in struct {
			KeyID string `json:"keyId"` // any recovery key ID of the partition
			Key   string `json:"key"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		key, err := parseRecoveryKey(in.Key)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		k := &BitLockerKey{Key: key, Client: id, At: time.Now()}
		path := ""
		if inv := s.store.Get().client(id).Inventory; inv != nil {
			for _, d := range inv.Disks {
				for _, p := range d.Partitions {
					if p.BitLocker != nil && slices.Contains(p.BitLocker.KeyIDs, in.KeyID) {
						path, k.KeyIDs = p.Path, p.BitLocker.KeyIDs
						k.Drive = strings.TrimSpace(d.Model+" "+sizeText(d.SizeBytes)) + ", " + p.Name
					}
				}
			}
		}
		if path == "" {
			httpError(w, http.StatusConflict, errors.New("that drive is not in this client any more"))
			return
		}
		if err := s.command(r.Context(), id, "Test BitLocker key of "+k.Drive, proto.CmdBitLockerTest, proto.BitLockerTest{Path: path, Key: key}, 70*time.Second); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		if s.save(w, func(st *State) error {
			st.BitLocker = append(slices.DeleteFunc(st.BitLocker, func(x *BitLockerKey) bool { return overlap(x.KeyIDs, k.KeyIDs) }), k)
			return nil
		}) {
			s.events.add(r.Context(), id, "BitLocker key saved for "+k.Drive, nil)
			writeJSON(w, ok)
		}
	})

	find := func(w http.ResponseWriter, r *http.Request) *BitLockerKey {
		for _, k := range s.store.Get().BitLocker {
			if slices.Contains(k.KeyIDs, r.PathValue("key")) {
				return k
			}
		}
		httpError(w, http.StatusNotFound, errors.New("no key is saved for that drive"))
		return nil
	}
	// Whoever finds a signed-in browser must not get the keys from it.
	mux.HandleFunc("POST /api/bitlocker/{key}/show", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Password string `json:"password"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		k := find(w, r)
		if k == nil {
			return
		}
		if code, err := s.checkAdmin(r, in.Password); err != nil {
			s.events.add(r.Context(), k.Client, "Show the BitLocker key of "+k.Drive, err)
			httpError(w, code, err)
			return
		}
		s.events.add(r.Context(), k.Client, "BitLocker key of "+k.Drive+" shown", nil)
		writeJSON(w, map[string]string{"key": k.Key})
	})
	mux.HandleFunc("DELETE /api/bitlocker/{key}", func(w http.ResponseWriter, r *http.Request) {
		k := find(w, r)
		if k != nil && s.save(w, func(st *State) error {
			st.BitLocker = slices.DeleteFunc(st.BitLocker, func(x *BitLockerKey) bool { return overlap(x.KeyIDs, k.KeyIDs) })
			return nil
		}) {
			s.events.add(r.Context(), k.Client, "BitLocker key deleted for "+k.Drive, nil)
			writeJSON(w, ok)
		}
	})
}
