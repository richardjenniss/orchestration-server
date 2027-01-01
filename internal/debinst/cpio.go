// Package debinst installs Debian without questions. The server uses it to
// make the files that the Debian installer is started with, and our program
// inside the installer uses it to pick the drive and to report the progress.
package debinst

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Entry is a file, folder or link in an archive for the kernel's first file
// system (cpio, "newc").
type Entry struct {
	Name string      // without a slash in front
	Mode fs.FileMode // with the type
	Link string      // target of a symbolic link
	Body []byte
	File string // or read it from here
	Size int64  // of File
}

const cpioEnd = "TRAILER!!!"

func (e *Entry) size() int64 {
	switch {
	case e.Mode&fs.ModeSymlink != 0:
		return int64(len(e.Link))
	case e.File != "":
		return e.Size
	}
	return int64(len(e.Body))
}

func pad(n int64) int64 { return (4 - n%4) % 4 }

// CpioSize is the length of the archive that WriteCpio makes.
func CpioSize(l []Entry) int64 {
	n := int64(0)
	for _, e := range append(l[:len(l):len(l)], Entry{Name: cpioEnd}) {
		head := 110 + int64(len(e.Name)) + 1
		n += head + pad(head) + e.size() + pad(e.size())
	}
	return n
}

// WriteCpio writes the archive. Everything in it belongs to root.
func WriteCpio(w io.Writer, l []Entry) error {
	for i, e := range l {
		if err := writeEntry(w, e, i+1); err != nil {
			return err
		}
	}
	return writeEntry(w, Entry{Name: cpioEnd}, 0)
}

func writeEntry(w io.Writer, e Entry, ino int) error {
	mode, links := uint32(0), 1
	switch {
	case e.Name == cpioEnd:
	case e.Mode.IsDir():
		mode, links = 0o040000, 2
	case e.Mode&fs.ModeSymlink != 0:
		mode = 0o120000
	default:
		mode = 0o100000
	}
	size := e.size()
	if size > 1<<32-1 {
		return fmt.Errorf("%s is too large", e.Name)
	}
	head := fmt.Sprintf("070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x", ino, mode|uint32(e.Mode.Perm()), 0, 0, links, 0, size, 0, 0, 0, 0, len(e.Name)+1, 0)
	head += e.Name + "\x00"
	zero := make([]byte, 4)
	if _, err := io.WriteString(w, head+string(zero[:pad(int64(len(head)))])); err != nil {
		return err
	}
	switch {
	case e.Mode&fs.ModeSymlink != 0:
		if _, err := io.WriteString(w, e.Link); err != nil {
			return err
		}
	case e.File != "":
		f, err := os.Open(e.File)
		if err != nil {
			return err
		}
		n, err := io.Copy(w, io.LimitReader(f, size))
		f.Close()
		if err == nil && n != size {
			err = fmt.Errorf("%s ended early", e.Name)
		}
		if err != nil {
			return err
		}
	default:
		if _, err := w.Write(e.Body); err != nil {
			return err
		}
	}
	_, err := w.Write(zero[:pad(size)])
	return err
}

// What the installer needs from its disc. The rest is for starting from it.
var discParts = []string{".disk", "cis", "debian", "dists", "firmware", "pool", "preseed.cfg"}

// Disc lists the files of a mounted installer disc, for the folder that the
// installer expects its disc in. Nothing has to be mounted there then.
func Disc(dir string) ([]Entry, error) {
	out := []Entry{{Name: "cdrom", Mode: fs.ModeDir | 0o755}}
	for _, part := range discParts {
		top := filepath.Join(dir, part)
		if _, err := os.Lstat(top); err != nil {
			continue
		}
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			e := Entry{Name: path.Join("cdrom", filepath.ToSlash(rel)), Mode: fi.Mode()}
			switch {
			case d.IsDir():
				e.Mode = fs.ModeDir | 0o755
			case fi.Mode()&fs.ModeSymlink != 0:
				if e.Link, err = os.Readlink(p); err != nil {
					return err
				}
			case fi.Mode().IsRegular():
				e.File, e.Size = p, fi.Size()
			default:
				return nil
			}
			out = append(out, e)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Check says whether a mounted disc is the hardened Debian installer.
func Check(dir string) error {
	for _, f := range []string{"install.amd/vmlinuz", "install.amd/initrd.gz", ".disk/info", "preseed.cfg", "cis/early.sh", "cis/ask.sh", "cis/late.sh", "cis/harden.sh"} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("this ISO is not the Debian installer with CIS hardening: %s is missing", f)
		}
	}
	return nil
}

// Info is the disc's own description, such as "Debian GNU/Linux 13.8.0 ...".
func Info(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, ".disk/info"))
	return strings.TrimSpace(string(b))
}
