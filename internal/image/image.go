// Package image describes drive backups. The client writes and restores them,
// the client and the server both look for them.
package image

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Methods of backing up a drive.
const (
	QemuImg   = "qemu-img"  // one VHDX file
	Partclone = "partclone" // a folder with one file per partition
	DD        = "dd"        // one file with every byte of the drive
)

// Known reports whether m is a method, so that nothing else gets saved.
func Known(m string) bool { return m == QemuImg || m == Partclone || m == DD }

// InfoFile is the description in a partclone folder. Backups that are one file
// have theirs next to them, with the same name and .json at the end.
const InfoFile = "drive.json"

// Info says what a backup was made of. A VHDX without a description still tells
// its size and how it starts.
type Info struct {
	Format      int       `json:"format"` // 1
	Method      string    `json:"method"`
	Client      string    `json:"client,omitempty"`
	Drive       string    `json:"drive,omitempty"`
	Made        time.Time `json:"made"`
	Source      string    `json:"source,omitempty"`   // the drive's stable path on the client
	ClientID    int       `json:"clientId,omitempty"` // scheduled backups only
	Schedule    string    `json:"schedule,omitempty"` // the schedule that made it, and may delete it
	DriveBytes  uint64    `json:"driveBytes"`         // 0 when unknown
	SectorBytes int       `json:"sectorBytes"`        // 0 when unknown
	Layout
	Parts []Part `json:"parts,omitempty"` // partclone only
	// TPM is that of the VM with this drive. Only the server that made the backup can read it.
	TPM []byte `json:"tpm,omitempty"`
}

// Layout is what the first sectors of a drive tell.
type Layout struct {
	Table string `json:"table,omitempty"` // gpt, dos or empty
	Boot  string `json:"boot,omitempty"`  // uefi, bios or empty: how a machine can start from it
}

// How a partition is stored in a partclone folder.
const (
	HowPartclone = "partclone" // used space only
	HowFull      = "full"      // every byte
	HowSwap      = "swap"      // made anew
	HowSkipped   = "skipped"   // comes back empty
)

type Part struct {
	Number int    `json:"number"` // 0: a file system on the whole drive, without a partition table
	FS     string `json:"fs,omitempty"`
	Label  string `json:"label,omitempty"`
	UUID   string `json:"uuid,omitempty"`
	Bytes  uint64 `json:"bytes"`
	How    string `json:"how"`
	File   string `json:"file,omitempty"`
	Stream uint64 `json:"stream,omitempty"` // length of the uncompressed file
	Sum    string `json:"sum,omitempty"`    // and its SHA-256
	Note   string `json:"note,omitempty"`
}

// Found is a backup on a storage.
type Found struct {
	Path string `json:"path"` // below the storage, with slashes
	Size uint64 `json:"size"`
	Info
	HasTPM bool `json:"hasTpm,omitempty"` // for the web interface, in place of TPM
}

const maxFound = 1000

// Read describes one backup. It fails for anything that isn't one.
func Read(root *os.Root, p string) (*Found, error) {
	fi, err := root.Stat(p)
	if err != nil {
		return nil, err
	}
	f := &Found{Path: p}
	if fi.IsDir() {
		if err := readInfo(root, filepath.Join(p, InfoFile), &f.Info); err != nil || f.Method != Partclone {
			return nil, errors.New("this folder is not a finished backup")
		}
		d, err := root.Open(p)
		if err != nil {
			return nil, err
		}
		defer d.Close()
		l, _ := d.Readdir(1000)
		for _, x := range l {
			f.Size += uint64(x.Size())
		}
		return f, nil
	}
	m := methodOf(p)
	if m == "" || !fi.Mode().IsRegular() {
		return nil, errors.New("this is not a backup")
	}
	if err := readInfo(root, p+".json", &f.Info); err != nil || f.Method != m {
		f.Info = Info{Format: 1, Method: m, Made: fi.ModTime()}
		if m == DD && strings.HasSuffix(strings.ToLower(p), ".img") {
			f.DriveBytes = uint64(fi.Size())
		}
	}
	f.Size = uint64(fi.Size())
	if m == QemuImg {
		file, err := root.Open(p)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		// The file itself knows best. It may have been changed in Hyper-V.
		size, sector, lay, err := readVHDX(file)
		if err != nil {
			return nil, err
		}
		f.DriveBytes, f.SectorBytes, f.Layout = size, sector, lay
	}
	return f, nil
}

func methodOf(p string) string {
	p = strings.ToLower(p)
	switch {
	case strings.HasSuffix(p, ".vhdx"):
		return QemuImg
	case strings.HasSuffix(p, ".img"), strings.HasSuffix(p, ".img.zst"), strings.HasSuffix(p, ".img.gz"):
		return DD
	}
	return ""
}

func readInfo(root *os.Root, p string, in *Info) error {
	f, err := root.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, in); err != nil {
		return err
	}
	if in.Format != 1 {
		return errors.New("this backup was made by a newer version")
	}
	return nil
}

// Write saves the description of a backup.
func (in Info) Write(p string) error {
	in.Format = 1
	b, err := json.MarshalIndent(in, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o644)
}

// List finds the backups below dir, the newest first.
func List(dir string) ([]Found, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	out := []Found{}
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == "." {
				return err
			}
			return nil // unreadable folder: skip it
		}
		if p == "." {
			return nil
		}
		n := d.Name()
		if strings.HasPrefix(n, ".") || strings.HasPrefix(n, "$") || n == "System Volume Information" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if len(out) >= maxFound {
			return fs.SkipAll
		}
		if d.IsDir() {
			if _, err := root.Stat(p + "/" + InfoFile); err == nil {
				if f, err := Read(root, p); err == nil {
					out = append(out, *f)
				}
				return fs.SkipDir
			}
			if strings.Count(p, "/") >= 4 {
				return fs.SkipDir
			}
			return nil
		}
		if methodOf(p) != "" {
			if f, err := Read(root, p); err == nil {
				out = append(out, *f)
			}
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].Made.After(out[j].Made) })
	return out, err
}

// ReadLayout looks at the partition table of a drive or of a copy of one.
func ReadLayout(r io.ReaderAt, sector int) Layout {
	mbr := make([]byte, 512)
	if _, err := r.ReadAt(mbr, 0); err != nil || mbr[510] != 0x55 || mbr[511] != 0xaa {
		return Layout{}
	}
	head := make([]byte, 512)
	if _, err := r.ReadAt(head, int64(sector)); err == nil && bytes.HasPrefix(head, []byte("EFI PART")) {
		l := Layout{Table: "gpt"}
		n, size := binary.LittleEndian.Uint32(head[80:]), binary.LittleEndian.Uint32(head[84:])
		if n > 1024 || size < 128 || size > 4096 {
			return l
		}
		t := make([]byte, n*size)
		if _, err := r.ReadAt(t, int64(binary.LittleEndian.Uint64(head[72:]))*int64(sector)); err != nil {
			return l
		}
		for i := uint32(0); i < n; i++ {
			switch typ := t[i*size:][:16]; {
			case bytes.Equal(typ, espType):
				l.Boot = "uefi"
				return l
			case bytes.Equal(typ, biosBootType):
				l.Boot = "bios"
			}
		}
		return l
	}
	if string(mbr[3:7]) == "NTFS" || string(mbr[54:57]) == "FAT" || string(mbr[82:85]) == "FAT" || string(mbr[3:8]) == "EXFAT" {
		return Layout{} // a file system without a partition table
	}
	l := Layout{}
	for i := 446; i < 510; i += 16 {
		if mbr[i+4] != 0 {
			l.Table = "dos"
			if mbr[i]&0x7f != 0 {
				return Layout{}
			}
			if mbr[i] == 0x80 {
				l.Boot = "bios"
			}
		}
	}
	return l
}

var (
	espType      = guid("c12a7328-f81f-11d2-ba4b-00a0c93ec93b")
	biosBootType = guid("21686148-6449-6e6f-744e-656564454649")

	vhdxBAT    = guid("2dc27766-f623-4200-9d64-115e9bfd4a08")
	vhdxMeta   = guid("8b7ca206-4790-4b9a-b8fe-575f050f886e")
	vhdxParams = guid("caa16737-fa36-4d43-b3b6-33f0aa44e76b")
	vhdxSize   = guid("2fa54224-cd1b-4876-b211-5dbed83bf4b8")
	vhdxSector = guid("8141bf1d-a96f-4709-ba47-f233a8faab5f")
)

// guid gives the bytes in which GPT and VHDX store an identifier.
func guid(s string) []byte {
	b := make([]byte, 0, 16)
	for i, p := range strings.Split(s, "-") {
		var x []byte
		for j := 0; j < len(p); j += 2 {
			x = append(x, unhex(p[j])<<4|unhex(p[j+1]))
		}
		if i < 3 { // little-endian
			for a, z := 0, len(x)-1; a < z; a, z = a+1, z-1 {
				x[a], x[z] = x[z], x[a]
			}
		}
		b = append(b, x...)
	}
	return b
}

func unhex(c byte) byte {
	if c >= 'a' {
		return c - 'a' + 10
	}
	return c - '0'
}

var errVHDX = errors.New("the VHDX file is damaged")

// readVHDX reads the size of the drive in a VHDX file and how it starts. See
// Microsoft's [MS-VHDX] for the format.
func readVHDX(r io.ReaderAt) (size uint64, sector int, lay Layout, err error) {
	le := binary.LittleEndian
	fail := func() (uint64, int, Layout, error) { return 0, 0, Layout{}, errVHDX }
	sig := make([]byte, 8)
	if _, err := r.ReadAt(sig, 0); err != nil || string(sig) != "vhdxfile" {
		return fail()
	}
	t := make([]byte, 64<<10)
	if _, err := r.ReadAt(t, 192<<10); err != nil || string(t[:4]) != "regi" {
		if _, err := r.ReadAt(t, 256<<10); err != nil || string(t[:4]) != "regi" {
			return fail()
		}
	}
	var bat, meta int64
	for i := 0; i < int(min(le.Uint32(t[8:]), 2047)); i++ {
		e := t[16+32*i:]
		switch {
		case bytes.Equal(e[:16], vhdxBAT):
			bat = int64(le.Uint64(e[16:]))
		case bytes.Equal(e[:16], vhdxMeta):
			meta = int64(le.Uint64(e[16:]))
		}
	}
	if bat <= 0 || meta <= 0 {
		return fail()
	}
	if _, err := r.ReadAt(t, meta); err != nil || string(t[:8]) != "metadata" {
		return fail()
	}
	block, parent := uint32(0), false
	for i := 0; i < int(min(le.Uint16(t[10:]), 2047)); i++ {
		e, v := t[32+32*i:], make([]byte, 8)
		r.ReadAt(v, meta+int64(le.Uint32(e[16:])))
		switch {
		case bytes.Equal(e[:16], vhdxParams):
			block, parent = le.Uint32(v), v[4]&2 != 0
		case bytes.Equal(e[:16], vhdxSize):
			size = le.Uint64(v)
		case bytes.Equal(e[:16], vhdxSector):
			sector = int(le.Uint32(v))
		}
	}
	if size == 0 || block < 1<<20 || sector != 512 && sector != 4096 {
		return fail()
	}
	if parent {
		return 0, 0, Layout{}, errors.New("this VHDX file only holds the changes to another one")
	}
	e := make([]byte, 8)
	if _, err := r.ReadAt(e, bat); err != nil {
		return fail()
	}
	const present = 6
	if x := le.Uint64(e); x&7 == present { // the first block, which holds the partition table
		lay = ReadLayout(io.NewSectionReader(r, int64(x&^0xfffff), int64(block)), sector)
	}
	return size, sector, lay, nil
}
