package image

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// gptDrive is the start of a drive with one partition of the given type.
func gptDrive(size int, typ []byte) []byte {
	b := make([]byte, size)
	b[446+4], b[510], b[511] = 0xee, 0x55, 0xaa
	copy(b[512:], "EFI PART")
	binary.LittleEndian.PutUint64(b[512+72:], 2)
	binary.LittleEndian.PutUint32(b[512+80:], 128)
	binary.LittleEndian.PutUint32(b[512+84:], 128)
	copy(b[1024:], typ)
	return b
}

// vhdx packs the start of a drive the way a dynamic VHDX file does.
func vhdx(drive []byte, size uint64) []byte {
	le := binary.LittleEndian
	b := make([]byte, 8<<20)
	copy(b, "vhdxfile")
	r := b[192<<10:]
	copy(r, "regi")
	le.PutUint32(r[8:], 2)
	copy(r[16:], vhdxBAT)
	le.PutUint64(r[32:], 3<<20)
	copy(r[48:], vhdxMeta)
	le.PutUint64(r[64:], 2<<20)
	m := b[2<<20:]
	copy(m, "metadata")
	le.PutUint16(m[10:], 3)
	for i, x := range []struct {
		id []byte
		v  uint64
	}{{vhdxParams, 1 << 20}, {vhdxSize, size}, {vhdxSector, 512}} {
		copy(m[32+32*i:], x.id)
		le.PutUint32(m[48+32*i:], uint32(64<<10+8*i))
		le.PutUint64(m[64<<10+8*i:], x.v)
	}
	le.PutUint64(b[3<<20:], 5<<20|6)
	copy(b[5<<20:6<<20], drive)
	return b
}

func TestLayout(t *testing.T) {
	mbr := make([]byte, 4096)
	mbr[510], mbr[511], mbr[446], mbr[450] = 0x55, 0xaa, 0x80, 7
	data := append([]byte{}, mbr...)
	data[446] = 0
	for name, x := range map[string]struct {
		b    []byte
		want Layout
	}{
		"uefi":  {gptDrive(1<<20, espType), Layout{"gpt", "uefi"}},
		"grub":  {gptDrive(1<<20, biosBootType), Layout{"gpt", "bios"}},
		"data":  {gptDrive(1<<20, vhdxBAT), Layout{"gpt", ""}},
		"mbr":   {mbr, Layout{"dos", "bios"}},
		"mbr2":  {data, Layout{"dos", ""}},
		"empty": {make([]byte, 4096), Layout{}},
	} {
		if got := ReadLayout(bytes.NewReader(x.b), 512); got != x.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	write := func(p string, b []byte) {
		t.Helper()
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write("old/from v1.vhdx", vhdx(gptDrive(1<<20, espType), 64<<30)) // no description, as in version 1.1
	os.Chtimes(filepath.Join(dir, "old/from v1.vhdx"), now, now.Add(-time.Hour))
	write("bad.vhdx", []byte("no"))
	write("x.iso", []byte("no"))
	write("copy.img.zst", []byte("zzz"))
	Info{Method: DD, DriveBytes: 5 << 30, Drive: "sda", Made: now}.Write(filepath.Join(dir, "copy.img.zst.json"))
	write("parts/part-1.img", make([]byte, 100))
	Info{Method: Partclone, DriveBytes: 7, Made: now.Add(-time.Minute), Parts: []Part{{Number: 1, How: HowFull}}}.Write(filepath.Join(dir, "parts/drive.json"))
	write("unfinished/part-1.raw", make([]byte, 100))
	write("$RECYCLE.BIN/y.img", nil)
	l, err := List(dir)
	if err != nil || len(l) != 3 {
		t.Fatalf("%v %+v", err, l)
	}
	if l[0].Path != "copy.img.zst" || l[0].DriveBytes != 5<<30 || l[0].Drive != "sda" || l[0].Size != 3 {
		t.Errorf("%+v", l[0])
	}
	if l[1].Path != "parts" || l[1].Method != Partclone || l[1].Size < 100 {
		t.Errorf("%+v", l[1])
	}
	if l[2].Path != "old/from v1.vhdx" || l[2].Method != QemuImg || l[2].DriveBytes != 64<<30 || l[2].Boot != "uefi" || l[2].SectorBytes != 512 {
		t.Errorf("%+v", l[2])
	}
}

// The real thing, where qemu-img is installed.
func TestRealVHDX(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("no qemu-img")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "d"), gptDrive(300<<20, espType), 0o644)
	if out, err := exec.Command("qemu-img", "convert", "-f", "raw", "-O", "vhdx", "-o", "subformat=dynamic", filepath.Join(dir, "d"), filepath.Join(dir, "d.vhdx")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	l, err := List(dir)
	if err != nil || len(l) != 1 || l[0].DriveBytes != 300<<20 || l[0].Boot != "uefi" {
		t.Fatalf("%v %+v", err, l)
	}
}
