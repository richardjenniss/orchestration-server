package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
)

const dump = `label: gpt
label-id: 61829F5C-B1A7-40BD-ACED-737E35A1CF03
device: /dev/sda
unit: sectors
first-lba: 34
last-lba: 1433566
sector-size: 512

/dev/sda2 : start=      206848, size=       32768, type=E3C9E316-0B5C-4DB8-817D-F92DF00215AE
/dev/sda1 : start=        2048, size=      204800, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name="start= 5"
`

func TestPartitionTable(t *testing.T) {
	if n := firstPartition(dump); n != 2048 {
		t.Error(n)
	}
	s := newTable(dump)
	if strings.Contains(s, "last-lba") || strings.Contains(s, "device:") || !strings.Contains(s, "first-lba: 34\n") || !strings.Contains(s, "label-id: 6182") {
		t.Error(s)
	}
}

func TestSpeedometer(t *testing.T) {
	var m speedometer
	at := time.Now()
	m.add(at, 0, 1000)
	if r, l := m.add(at.Add(time.Second), 1, 1000); r != 0 || l != 0 {
		t.Error("too early to tell", r, l)
	}
	if r, l := m.add(at.Add(10*time.Second), 10, 1000); r != 10 || l != 90 {
		t.Error(r, l)
	}
	m.add(at.Add(100*time.Second), 11, 1000) // it got slow
	if r, _ := m.add(at.Add(131*time.Second), 12, 1000); r >= 1 {
		t.Error("the old speed still counts", r)
	}
}

func TestRunCopy(t *testing.T) {
	j := &job{}
	err := runCopy(context.Background(), j, t.TempDir(), `printf '500 bytes (500 B) copied, 1 s, 500 B/s\r'; echo '1+0 records in'`, 1000)
	if err != nil || j.st.Percent != 50 {
		t.Errorf("%v %+v", err, j.st)
	}
	err = runCopy(context.Background(), j, t.TempDir(), `printf 'Partition 2 (12.50/100%%)\r'`, 1000)
	if err != nil || j.st.Percent != 12.5 {
		t.Errorf("%v %+v", err, j.st)
	}
	// A failure at the start of a pipe counts, and the reason is not dd's statistics.
	err = runCopy(context.Background(), j, t.TempDir(), `(echo 'dd: no space' >&2; echo '1+0 records out' >&2; exit 1) | cat`, 1000)
	if err == nil || err.Error() != "dd: no space" {
		t.Error(err)
	}
}

func TestFits(t *testing.T) {
	in := image.Info{DriveBytes: 100, SectorBytes: 512}
	if fits(in, 100, 512) != nil || fits(image.Info{}, 1, 4096) != nil {
		t.Error("refused")
	}
	if fits(in, 99, 512) == nil || fits(in, 100, 4096) == nil {
		t.Error("accepted")
	}
}

func TestPartcloneError(t *testing.T) {
	if s := partcloneError([]byte("Partclone v0.3\nerror: NTFS Volume is dirty.\nPartclone fail, please check /x !\n")); s != "error: NTFS Volume is dirty" {
		t.Error(s)
	}
}

func TestPlan(t *testing.T) {
	for typ, x := range map[string]struct {
		fs, how string
		skip    bool
	}{"0x5": {"", "", false}, "a": {"BitLocker", image.HowFull, false}, "b": {"swap", image.HowSwap, false}, "c": {"", image.HowFull, false}, "d": {"LVM2_member", image.HowFull, false}, "e": {"BitLocker", image.HowSkipped, true}} {
		p := savePart{Part: image.Part{FS: x.fs, Bytes: 9}}
		if p.plan(typ, x.skip); p.How != x.how || (p.How == image.HowFull) != (p.used == 9) {
			t.Errorf("%s: %+v", x.fs, p)
		}
	}
}
