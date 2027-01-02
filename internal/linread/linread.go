// Package linread reads the version and the installed packages of a Linux from
// its files. Those can belong to a container, so nothing in them is trusted.
package linread

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"syscall"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const (
	maxFile     = 64 << 20
	maxPackages = 20000
)

// RPMQuery makes rpm list its packages the way that Read understands.
var RPMQuery = []string{"rpm", "-qa", "--qf", `%{NAME}\t%{VERSION}-%{RELEASE}\t%{EPOCHNUM}\t%{SOURCERPM}\n`}

// Read describes the Linux in fsys. rpm runs RPMQuery in it, because no other
// program can read that list. It is nil when nothing can run there.
func Read(fsys fs.FS, rpm func() ([]byte, error)) (w proto.Windows, notes []string, err error) {
	release := fields(cmp.Or(read(fsys, "etc/os-release"), read(fsys, "usr/lib/os-release")))
	if len(release) == 0 {
		return w, nil, errors.New("no Linux was found")
	}
	w = proto.Windows{Linux: true, Hostname: clean(read(fsys, "etc/hostname")), Product: cmp.Or(release["NAME"], "Linux"),
		Release: cmp.Or(release["VERSION"], release["VERSION_ID"], release["BUILD_ID"]), Keys: []proto.ProductKey{}, Software: []proto.Software{},
		Distro: strings.ToLower(release["ID"]), DistroVersion: release["VERSION_ID"]}
	var l []proto.Software
	switch {
	case exists(fsys, "var/lib/dpkg/status"):
		l = dpkg(read(fsys, "var/lib/dpkg/status"))
	case exists(fsys, "lib/apk/db/installed"):
		l = apk(read(fsys, "lib/apk/db/installed"))
	case exists(fsys, "usr/lib/apk/db/installed"):
		l = apk(read(fsys, "usr/lib/apk/db/installed"))
	case exists(fsys, "var/lib/pacman/local"):
		l = pacman(fsys)
	case exists(fsys, "var/lib/rpm"), exists(fsys, "usr/lib/sysimage/rpm"):
		if rpm == nil {
			notes = append(notes, "The packages of "+w.Product+" can only be read while it runs.")
			break
		}
		b, err := rpm()
		if err != nil {
			notes = append(notes, fmt.Sprintf("The packages of %s could not be read: %v", w.Product, err))
			break
		}
		l = lines(b)
	default:
		notes = append(notes, "The list of packages of "+w.Product+" was not found.")
	}
	seen := map[proto.Software]bool{}
	for _, p := range l {
		if p.Name, p.Version = clean(p.Name), clean(p.Version); p.Name != "" && !seen[p] {
			seen[p] = true
			p.Source, p.SourceVersion = clean(p.Source), clean(p.SourceVersion)
			w.Software = append(w.Software, p)
		}
	}
	slices.SortFunc(w.Software, func(a, b proto.Software) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	if len(w.Software) > maxPackages {
		w.Software = w.Software[:maxPackages]
		notes = append(notes, fmt.Sprintf("Only the first %d packages were read.", maxPackages))
	}
	return w, notes, nil
}

func clean(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	return s
}

func exists(fsys fs.FS, name string) bool { _, err := fs.Stat(fsys, name); return err == nil }

func read(fsys fs.FS, name string) string {
	f, err := fsys.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, maxFile))
	return string(b)
}

// fields reads lines such as NAME="Debian GNU/Linux".
func fields(s string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(k, "#") {
			out[k] = clean(strings.Trim(v, `"'`))
		}
	}
	return out
}

func dpkg(s string) (out []proto.Software) {
	for _, blk := range strings.Split(s, "\n\n") {
		p, installed := proto.Software{}, false
		for _, l := range strings.Split(blk, "\n") {
			k, v, _ := strings.Cut(l, ": ")
			switch k {
			case "Package":
				p.Name = v
			case "Version":
				p.Version = v
			case "Source": // openssl, or gcc-defaults (1.220)
				p.Source, p.SourceVersion, _ = strings.Cut(strings.TrimSuffix(v, ")"), " (")
			case "Status":
				installed = strings.HasSuffix(strings.TrimSpace(v), " installed")
			}
		}
		if installed {
			out = append(out, p)
		}
	}
	return out
}

func apk(s string) (out []proto.Software) {
	for _, blk := range strings.Split(s, "\n\n") {
		p := proto.Software{}
		for _, l := range strings.Split(blk, "\n") {
			if v, ok := strings.CutPrefix(l, "P:"); ok {
				p.Name = v
			} else if v, ok := strings.CutPrefix(l, "V:"); ok {
				p.Version = v
			} else if v, ok := strings.CutPrefix(l, "o:"); ok && v != p.Name {
				p.Source = v
			}
		}
		out = append(out, p)
	}
	return out
}

func pacman(fsys fs.FS) (out []proto.Software) {
	const dir = "var/lib/pacman/local"
	l, _ := fs.ReadDir(fsys, dir)
	for _, e := range l[:min(len(l), maxPackages)] {
		p, what := proto.Software{}, ""
		for _, l := range strings.Split(read(fsys, path.Join(dir, e.Name(), "desc")), "\n") {
			switch {
			case strings.HasPrefix(l, "%"):
				what = l
			case l != "" && what == "%NAME%":
				p.Name = l
			case l != "" && what == "%VERSION%":
				p.Version = l
			}
		}
		out = append(out, p)
	}
	return out
}

func lines(b []byte) (out []proto.Software) {
	s := bufio.NewScanner(bytes.NewReader(b))
	for s.Scan() {
		f := strings.Split(s.Text(), "\t")
		if len(f) < 2 || f[0] == "gpg-pubkey" { // a key, not a program
			continue
		}
		p := proto.Software{Name: f[0], Version: f[1]}
		if len(f) == 4 {
			if f[2] != "0" && f[2] != "(none)" { // it counts more than the version
				p.SourceVersion = f[2] + ":" + f[1]
			}
			// openssl-3.2.2-6.el9.src.rpm
			n := strings.TrimSuffix(f[3], ".src.rpm")
			for range 2 {
				if i := strings.LastIndexByte(n, '-'); i > 0 {
					n = n[:i]
				}
			}
			if n != "(none)" && n != p.Name {
				p.Source = n
			}
		}
		out = append(out, p)
	}
	return out
}

// Output runs a program that may print as much as it likes, and may leave
// others behind that keep its output open. ctx ends both.
func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	p, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer context.AfterFunc(ctx, func() { p.Close() })()
	b, err := io.ReadAll(io.LimitReader(p, maxFile))
	if len(b) == maxFile {
		cmd.Process.Kill()
	}
	return b, errors.Join(err, cmd.Wait())
}

// Dir is the file system in a folder. Links can't lead out of it, and a pipe
// in place of a file can't hold up the reader.
type Dir struct{ *os.Root }

func (d Dir) Open(name string) (fs.File, error) {
	return d.Root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// Kernel names the running Linux and its architecture.
func Kernel() (version, arch string) {
	var u syscall.Utsname
	if syscall.Uname(&u) != nil {
		return "", ""
	}
	text := func(l [65]int8) string {
		var b []byte
		for _, c := range l {
			if c == 0 {
				break
			}
			b = append(b, byte(c))
		}
		return string(b)
	}
	return text(u.Release), text(u.Machine)
}
