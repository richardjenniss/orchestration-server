package agent

import (
	"context"
	"crypto/md5"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestQuarantine(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "Users", "Ann", "bad.exe")
	os.MkdirAll(filepath.Dir(name), 0o755)
	body := slices.Repeat([]byte("bad!"), 1<<19)
	os.WriteFile(name, body, 0o644)
	sum, _ := hashFile(name)
	f := &proto.Finding{Path: "Users/Ann/bad.exe", Virus: "X", SHA256: "other", State: proto.FoundOpen}
	if err := actOn(dir, f, proto.ScanDelete); err == nil {
		t.Fatal("a changed file was deleted")
	}
	f.SHA256 = sum
	if err := actOn(dir, f, proto.ScanQuarantine); err != nil || f.State != proto.FoundQuarantined {
		t.Fatal(err)
	}
	q := filepath.Join(dir, quarantineDir, f.Quarantine+".bin")
	if got, _ := hashFile(q); got == sum || got == "" {
		t.Error("the file can still be run in quarantine")
	}
	if _, err := os.Lstat(name); err == nil {
		t.Error("the file is still there")
	}
	// The scan leaves the quarantine alone.
	walk(t.Context(), &volume{dir: dir, kind: proto.VolumeWindows}, true, func(rel string, _ int64) { t.Error("scans ", rel) })
	os.WriteFile(name, nil, 0o644)
	if err := actOn(dir, f, proto.ScanRestore); err == nil {
		t.Error("another file was overwritten")
	}
	os.Remove(name)
	if err := actOn(dir, f, proto.ScanRestore); err != nil || f.State != proto.FoundRestored {
		t.Fatal(err)
	}
	if got, _ := hashFile(name); got != sum {
		t.Error("the file came back damaged")
	}
	// A file with two names stays usable under the other one.
	os.Link(name, name+"2")
	actOn(dir, f, proto.ScanQuarantine)
	if got, _ := hashFile(name + "2"); got != sum {
		t.Error("the other name was damaged")
	}
	if err := actOn(dir, f, proto.ScanPurge); err != nil || f.State != proto.FoundDeleted {
		t.Error(err)
	}
	if l, _ := os.ReadDir(filepath.Join(dir, quarantineDir)); len(l) != 0 {
		t.Error(l)
	}
	// A link must not lead out of the volume.
	out := t.TempDir()
	os.WriteFile(out+"/x", body, 0o644)
	os.Symlink(out, dir+"/link")
	if err := actOn(dir, &proto.Finding{Path: "link/x", SHA256: sum}, proto.ScanDelete); err == nil {
		t.Error("left the volume")
	}
}

func TestWhatIsScanned(t *testing.T) {
	for _, x := range []struct {
		k            proto.VolumeKind
		dir          string
		files, below bool
	}{
		{proto.VolumeWindows, "", true, true},
		{proto.VolumeWindows, "Users/Ann/AppData", true, true},
		{proto.VolumeWindows, "Windows", true, true},
		{proto.VolumeWindows, "Windows/System32", true, true},
		{proto.VolumeWindows, "Windows/System32/en-US", false, false},
		{proto.VolumeWindows, "Windows/WinSxS", false, false},
		{proto.VolumeWindows, "Program Files", false, false},
		{proto.VolumeLinux, "var", false, true},
		{proto.VolumeLinux, "var/lib", false, false},
		{proto.VolumeEFI, "EFI/Boot", true, true},
	} {
		if f, b := quick(x.k, x.dir); f != x.files || b != x.below {
			t.Errorf("%d %s: %v %v", x.k, x.dir, f, b)
		}
	}
	for p, want := range map[string]bool{"Windows/System32/ntoskrnl.exe": true, "windows/temp/a.exe": false, "Users/a.exe": false, "bootmgr": true, "WindowsOld/a": false} {
		if proto.SystemFile(proto.VolumeWindows, p) != want {
			t.Error(p)
		}
	}
	for s, want := range map[string]string{"fd[10]: Win.Test.EICAR_HDB-1 FOUND": "Win.Test.EICAR_HDB-1", "fd[9]: OK": ""} {
		if v, err := clamReply(s); v != want || err != nil {
			t.Error(s, v, err)
		}
	}
	if _, err := clamReply("fd[9]: Can't allocate memory ERROR"); err == nil {
		t.Error("an error is no result")
	}
}

// TestRealScan uses ClamAV and real file systems, where a machine has them.
func TestRealScan(t *testing.T) {
	for _, p := range []string{"clamd", "mkntfs", "ntfs-3g", "mkfs.ext4", "losetup"} {
		if _, err := exec.LookPath(p); err != nil || os.Geteuid() != 0 {
			t.Skip("needs root and ", p)
		}
	}
	// A harmless file that every virus scanner reports.
	eicar := []byte(`X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR` + `-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`)
	sum := md5.Sum(eicar)
	c, err := startClamd(t.Context(), func(_ context.Context, dir string) error {
		return os.WriteFile(dir+"/test.hdb", fmt.Appendf(nil, "%x:%d:Win.Test.EICAR_HDB-1\n", sum, len(eicar)), 0o644)
	})
	if err != nil {
		t.Skip("ClamAV doesn't run here: ", err)
	}
	defer c.stop()
	for fsType, mkfs := range map[string][]string{"ntfs": {"mkntfs", "-q", "-F", "-f"}, "ext4": {"mkfs.ext4", "-q", "-F"}} {
		img := filepath.Join(t.TempDir(), "img")
		os.WriteFile(img, nil, 0o600)
		os.Truncate(img, 64<<20)
		if out, err := exec.Command(mkfs[0], append(mkfs[1:], img)...).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
		dev, err := exec.Command("losetup", "--find", "--show", img).Output()
		if err != nil {
			t.Skip("no loop devices")
		}
		part := proto.Partition{Name: "x", Path: strings.TrimSpace(string(dev)), FSType: fsType}
		defer exec.Command("losetup", "-d", part.Path).Run()
		v, err := openVolume(t.Context(), part, nil, true)
		if err != nil {
			t.Fatal(fsType, ": ", err)
		}
		os.MkdirAll(v.dir+"/Users/Zoë", 0o755)
		os.WriteFile(v.dir+"/Users/Zoë/bad file.com", eicar, 0o600)
		os.WriteFile(v.dir+"/Users/good.txt", []byte("fine"), 0o644)
		v.close()
		if v, err = openVolume(t.Context(), part, nil, false); err != nil {
			t.Fatal(fsType, ": ", err)
		}
		if os.WriteFile(v.dir+"/new", nil, 0o644) == nil {
			t.Error("the drive can be written to during a scan")
		}
		var found []proto.Finding
		n := 0
		walk(t.Context(), v, true, func(rel string, _ int64) {
			n++
			virus, _, err := c.file(t.Context(), filepath.Join(v.dir, rel))
			if err != nil {
				t.Error(err)
			}
			if virus != "" {
				f := proto.Finding{Volume: part.Path, Path: rel, Virus: virus, State: proto.FoundOpen}
				f.SHA256, _ = hashFile(filepath.Join(v.dir, rel))
				found = append(found, f)
			}
		})
		v.close()
		if n != 2 || len(found) != 1 || found[0].Path != "Users/Zoë/bad file.com" || !strings.HasPrefix(found[0].Virus, "Win.Test.EICAR_HDB-1") {
			t.Fatalf("%s: %d files, %+v", fsType, n, found)
		}
		cleanFound(t.Context(), part, &proto.StartScan{Action: proto.ScanQuarantine}, found)
		if found[0].State != proto.FoundQuarantined || found[0].Detail != "" {
			t.Errorf("%s: %+v", fsType, found[0])
		}
		if v, err = openVolume(t.Context(), part, nil, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(v.dir, found[0].Path)); err == nil {
			t.Error("the file is still there")
		}
		v.close()
	}
}
