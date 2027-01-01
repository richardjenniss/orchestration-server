package server

import (
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

// readWIM lists the images in a WIM or ESD file. Their description is a piece
// of XML that is never compressed, so no WIM library is needed.
func readWIM(r io.ReaderAt) ([]unattend.Image, error) {
	h := make([]byte, 208)
	if _, err := r.ReadAt(h, 0); err != nil || string(h[:8]) != "MSWIM\x00\x00\x00" {
		return nil, errors.New("the Windows image in this ISO can't be read")
	}
	size := binary.LittleEndian.Uint64(h[72:]) & (1<<56 - 1)
	off := binary.LittleEndian.Uint64(h[80:])
	if size < 4 || size > 16<<20 || size%2 != 0 || off > 1<<50 {
		return nil, errors.New("the Windows image in this ISO is damaged")
	}
	b := make([]byte, size)
	if _, err := r.ReadAt(b, int64(off)); err != nil {
		return nil, fmt.Errorf("the Windows image in this ISO is damaged: %w", err)
	}
	u := make([]uint16, size/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	var d struct {
		Images []struct {
			Index   int    `xml:"INDEX,attr"`
			Name    string `xml:"NAME"`
			Display string `xml:"DISPLAYNAME"`
			Bytes   uint64 `xml:"TOTALBYTES"`
			Windows struct {
				Arch      int      `xml:"ARCH"`
				Edition   string   `xml:"EDITIONID"`
				Type      string   `xml:"INSTALLATIONTYPE"`
				Languages []string `xml:"LANGUAGES>LANGUAGE"`
				Default   string   `xml:"LANGUAGES>DEFAULT"`
				Build     string   `xml:"VERSION>BUILD"`
			} `xml:"WINDOWS"`
		} `xml:"IMAGE"`
	}
	text := strings.TrimPrefix(string(utf16.Decode(u)), "\ufeff")
	if err := xml.Unmarshal([]byte(text), &d); err != nil {
		return nil, errors.New("the Windows image in this ISO has no readable description")
	}
	out := []unattend.Image{}
	for _, x := range d.Images {
		i := unattend.Image{Index: x.Index, Name: x.Display, Edition: x.Windows.Edition, Build: x.Windows.Build, Bytes: x.Bytes,
			Arch: map[int]string{0: "x86", 9: "x64", 12: "arm64"}[x.Windows.Arch], Languages: []string{}, Core: strings.EqualFold(x.Windows.Type, "Server Core")}
		if i.Name == "" {
			i.Name = x.Name
		}
		if i.Name == "" {
			i.Name = fmt.Sprintf("Image %d", x.Index)
		}
		if x.Windows.Default != "" {
			i.Languages = append(i.Languages, x.Windows.Default)
		}
		for _, l := range x.Windows.Languages {
			if !slices.Contains(i.Languages, l) {
				i.Languages = append(i.Languages, l)
			}
		}
		out = append(out, i)
	}
	return out, nil
}

// windowsImages opens an ISO on a storage and lists the editions in it.
func (s *Server) windowsImages(ref proto.ISORef) ([]unattend.Image, error) {
	l := s.storage.Live(ref.Storage)
	i := slices.IndexFunc(l.ISOs, func(f ISOFile) bool { return f.Path == ref.Path })
	if i < 0 { // also keeps out paths that lead elsewhere
		return nil, errors.New("this ISO is not available now")
	}
	key := fmt.Sprintf("%s/%s/%d", ref.Storage, ref.Path, l.ISOs[i].Size)
	s.imgMu.Lock()
	defer s.imgMu.Unlock()
	if v, ok := s.images[key]; ok {
		return v, nil
	}
	dir, err := os.MkdirTemp("", "orch-iso-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(dir)
	iso := filepath.Join(s.cfg.StorageDir, ref.Storage, filepath.FromSlash(ref.Path))
	if _, err := s.sys.run("mount", "-t", "udf,iso9660", "-o", "ro,loop,nosuid,nodev,noexec", "--", iso, dir); err != nil {
		return nil, fmt.Errorf("the ISO can't be opened: %w", err)
	}
	defer s.sys.run("umount", dir)
	for _, n := range []string{"install.wim", "install.esd", "install.swm"} {
		f, err := openFold(dir, "sources", n)
		if err != nil {
			continue
		}
		defer f.Close()
		v, err := readWIM(f)
		if err == nil {
			s.images[key] = v
		}
		return v, err
	}
	return nil, errors.New("this ISO is not a Windows installation medium")
}

// openFold opens a file without regard to upper and lower case.
func openFold(dir string, parts ...string) (*os.File, error) {
	for _, p := range parts {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(ents, func(e os.DirEntry) bool { return strings.EqualFold(e.Name(), p) })
		if i < 0 {
			return nil, os.ErrNotExist
		}
		dir = filepath.Join(dir, ents[i].Name())
	}
	return os.Open(dir)
}
