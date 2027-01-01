package winread

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	winreg "golang.org/x/sys/windows/registry"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/regf"
)

// live is a part of the registry of the Windows that runs now.
type live struct {
	root   winreg.Key
	prefix string
}

func (l live) key(path string) regKey { return liveKey{l.root, l.prefix + path} }

// liveKey opens its key for each question, so nothing has to be closed.
type liveKey struct {
	root winreg.Key
	path string
}

func (k liveKey) open(f func(winreg.Key)) bool {
	h, err := winreg.OpenKey(k.root, k.path, winreg.READ|winreg.WOW64_64KEY)
	if err != nil {
		return false
	}
	defer h.Close()
	f(h)
	return true
}

func (k liveKey) Exists() bool { return k.open(func(winreg.Key) {}) }

func (k liveKey) Text(name string) (s string) {
	k.open(func(h winreg.Key) { s, _, _ = h.GetStringValue(name) })
	return strings.TrimSpace(s)
}

func (k liveKey) Number(name string) (n uint64, ok bool) {
	k.open(func(h winreg.Key) {
		v, _, err := h.GetIntegerValue(name)
		n, ok = v, err == nil
	})
	return n, ok
}

func (k liveKey) data(name string) (b []byte) {
	k.open(func(h winreg.Key) {
		n, _, err := h.GetValue(name, nil)
		if err != nil || n == 0 {
			return
		}
		b = make([]byte, n)
		if n, _, err = h.GetValue(name, b); err != nil {
			b = nil
			return
		}
		b = b[:n]
	})
	return b
}

func (k liveKey) subkeys(f func(regKey) bool) {
	var l []string
	k.open(func(h winreg.Key) { l, _ = h.ReadSubKeyNames(-1) })
	for _, n := range l {
		if !f(liveKey{k.root, k.path + `\` + n}) {
			return
		}
	}
}

// ReadLive is ReadGuest for the Windows that runs now.
func ReadLive() (w proto.Windows, notes []string, err error) {
	var people []registry
	const profiles = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`
	liveKey{winreg.LOCAL_MACHINE, profiles}.subkeys(func(k regKey) bool {
		sid := filepath.Base(k.(liveKey).path)
		if !strings.HasPrefix(sid, "S-1-5-21-") && !strings.HasPrefix(sid, "S-1-12-1-") { // accounts of services
			return true
		}
		if (liveKey{winreg.USERS, sid}).Exists() { // somebody who is signed in
			people = append(people, live{winreg.USERS, sid + `\`})
			return true
		}
		dir := k.Text("ProfileImagePath")
		if x, err := winreg.ExpandString(dir); err == nil {
			dir = x
		}
		h, err := regf.Open(filepath.Join(dir, "NTUSER.DAT"))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				notes = append(notes, userNote(filepath.Base(dir), err))
			}
			return true
		}
		people = append(people, hiveFile{h})
		return true
	})
	w, err = read(live{winreg.LOCAL_MACHINE, `SOFTWARE\`}, live{winreg.LOCAL_MACHINE, `SYSTEM\`}, people, "")
	return w, notes, err
}
