package server

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// A server that is installed on a local drive has each version in a folder of
// its own, system-xxxxxxxx. GRUB chooses between them by the variables in its
// environment file:
//
//	slot    the version that works
//	old     the one before, kept to go back to
//	try     a new version, to start once. GRUB removes this before it starts it.
//	tried   the version that GRUB started that way
//
// So when a new version does not start, the next start is the old one again.
// The new one becomes "slot" when it has run for a while, see update.go.

const (
	sysLabel  = "ORCH-LOCAL" // file systems on the drive that the server is installed on
	saveLabel = "ORCH-SAVE"
	espLabel  = "ORCH-EFI"
)

var slotRE = regexp.MustCompile(`^system-[0-9a-f]{8}$`)

func newSlot() string { return "system-" + randomHex(4) }

// systemFiles are what a version consists of. args.cfg sets the variable
// "args" to what its kernel wants on the command line.
var systemFiles = []string{"vmlinuz", "initrd.img", "filesystem.squashfs", "args.cfg", "version"}

// clientFiles are in the folder "client" of a version. Add none: the version
// before an update copies them, and doesn't know new ones.
var clientFiles = []string{"vmlinuz", "initrd.img", "filesystem.squashfs"}

// bootArg returns a parameter of the kernel's command line.
func bootArg(cmdline, name string) (value string, found bool) {
	for _, f := range strings.Fields(cmdline) {
		if k, v, _ := strings.Cut(f, "="); k == name {
			value, found = v, true
		}
	}
	return
}

// runningSystem is the folder on the medium that this server was started from.
func runningSystem() string {
	p, _ := bootArg(sysfs("/proc/cmdline"), "live-media-path")
	return strings.Trim(p, "/")
}

// runningSlot is empty unless the server runs from a local drive.
func runningSlot() string {
	if p := runningSystem(); slotRE.MatchString(p) {
		return p
	}
	return ""
}

// bootDir has the files that clients start from.
func bootDir() string {
	if p := runningSlot(); p != "" {
		return filepath.Join(liveMedium, p, "client")
	}
	return filepath.Join(liveMedium, "client")
}

// ---- the environment file ----

const (
	envFile = "boot/grub/grubenv"
	envSize = 1024
	envHead = "# GRUB Environment Block\n"
)

type bootEnv map[string]string

func parseEnv(b []byte) bootEnv {
	e := bootEnv{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
			e[k] = v
		}
	}
	return e
}

func (e bootEnv) encode() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(envHead)
	for _, k := range []string{"slot", "old", "try", "tried", "failed"} {
		if v := e[k]; v != "" {
			if strings.ContainsAny(v, "\n\\") {
				return nil, errors.New("not a valid value for the boot loader")
			}
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	if b.Len() > envSize {
		return nil, errors.New("too much for the boot loader")
	}
	for b.Len() < envSize {
		b.WriteByte('#')
	}
	return b.Bytes(), nil
}

func readEnv(root string) (bootEnv, error) {
	b, err := os.ReadFile(filepath.Join(root, envFile))
	if err != nil {
		return nil, err
	}
	return parseEnv(b), nil
}

// writeEnv keeps the file's place on the drive, because GRUB writes to it
// without knowing the file system's journal.
func writeEnv(root string, e bootEnv) error {
	b, err := e.encode()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(root, envFile), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteAt(b, 0)
	return errors.Join(err, f.Sync(), f.Close())
}

// grubConfig is the same for every version. What differs is in its args.cfg.
const grubConfig = `set timeout=3
set default=0
insmod all_video
if [ "$grub_platform" = efi ]; then set gfxpayload=keep; else set gfxpayload=auto,1024x768; fi
load_env
set pick=$slot
set extra=
if [ -n "$try" ]; then
  set pick=$try
  set extra="orch.try panic=30"
  set tried=$try
  set try=
  save_env try tried
fi
menuentry "Orchestration Server" {
  source /$pick/args.cfg
  linux /$pick/vmlinuz live-media-path=$pick $args $extra quiet loglevel=3
  initrd /$pick/initrd.img
}
menuentry "Orchestration Server (simple graphics, show messages)" {
  source /$pick/args.cfg
  linux /$pick/vmlinuz live-media-path=$pick $args $extra nomodeset
  initrd /$pick/initrd.img
}
if [ -n "$old" ]; then
  menuentry "Orchestration Server, the version before" {
    source /$old/args.cfg
    linux /$old/vmlinuz live-media-path=$old $args quiet loglevel=3
    initrd /$old/initrd.img
  }
fi
`

// ---- writing to the system's own file system ----

var mediumMu sync.Mutex

// withMedium makes the file system that the server runs from writable while fn
// runs. Going back to read-only also empties its journal, which GRUB can't read.
func (s *Server) withMedium(fn func(root string) error) error {
	mediumMu.Lock()
	defer mediumMu.Unlock()
	if _, err := s.sys.run("mount", "-o", "remount,rw", liveMedium); err != nil {
		return errors.New("the system drive can't be written to")
	}
	err := fn(liveMedium)
	if _, e := s.sys.run("mount", "-o", "remount,ro", liveMedium); e != nil && err == nil {
		err = errors.New("the system drive could not be closed properly")
	}
	return err
}
