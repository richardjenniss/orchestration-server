package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// bootEntries lists the programs on this machine's own drives that the UEFI
// firmware knows. Entries for the network, for a whole USB drive or for the
// firmware's own tools can't be started from outside, so they are left out.
func bootEntries() []proto.BootEntry {
	out, err := exec.Command("efibootmgr", "-v").Output()
	if err != nil {
		return nil
	}
	return parseBootEntries(string(out))
}

var (
	efiLineRE = regexp.MustCompile(`^Boot([0-9A-F]{4})(\*?) (.*?)\t(.*)$`)
	efiPathRE = regexp.MustCompile(`HD\((\d+),(GPT|MBR),([0-9a-fA-Fx-]+),[^)]*\)/(?:File\()?(\\[^)]*?\.(?i:efi))`)
)

func parseBootEntries(s string) []proto.BootEntry {
	var l []proto.BootEntry
	for _, line := range strings.Split(s, "\n") {
		m := efiLineRE.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil || m[2] == "" { // the firmware skips inactive entries too
			continue
		}
		p := efiPathRE.FindStringSubmatch(m[4])
		if p == nil {
			continue
		}
		id := strings.ToLower(p[3])
		if p[2] == "MBR" {
			var sig, n uint32
			fmt.Sscanf(id, "0x%x", &sig)
			fmt.Sscan(p[1], &n)
			id = fmt.Sprintf("%08x-%02x", sig, n)
		}
		l = append(l, proto.BootEntry{Number: m[1], Name: strings.TrimSpace(m[3]), Partition: id, File: p[4]})
	}
	if m := bootOrderRE.FindStringSubmatch(s); m != nil {
		var sorted []proto.BootEntry
		order := strings.Split(m[1], ",")
		for _, n := range order {
			for _, e := range l {
				if e.Number == n {
					sorted = append(sorted, e)
				}
			}
		}
		for _, e := range l {
			if !strings.Contains(m[1], e.Number) {
				sorted = append(sorted, e)
			}
		}
		l = sorted
	}
	return l
}

// biosBoot reports whether an older BIOS could start a drive, and the number
// that the BIOS gave it.
func biosBoot(dev, sys string) (bool, string) {
	f, err := os.Open(dev)
	if err != nil {
		return false, ""
	}
	defer f.Close()
	b := make([]byte, 512)
	if _, err := io.ReadFull(f, b); err != nil {
		return false, ""
	}
	return bootSector(b), matchEDD("/sys/firmware/edd", binary.LittleEndian.Uint32(b[0x1b8:]), counter(sys+"/size"))
}

func bootSector(b []byte) bool {
	if b[510] != 0x55 || b[511] != 0xaa {
		return false
	}
	for _, x := range b[:440] {
		if x != 0 {
			return true
		}
	}
	return false
}

// ---- Wake-on-LAN ----

var wakeRE = regexp.MustCompile(`(?m)^\s*Supports Wake-on: (\S+)`)

func canWake(nic string) bool {
	out, _ := exec.Command("ethtool", nic).Output()
	m := wakeRE.FindSubmatch(out)
	return m != nil && strings.Contains(string(m[1]), "g")
}

// allowWake lets a magic packet turn this machine on after it was powered off.
func allowWake(ctx context.Context) {
	for _, n := range physicalNICs() {
		if n.Wake {
			run(ctx, "ethtool", "-s", n.Name, "wol", "g")
		}
	}
}

// rereadTables makes Linux see what the VM did to the partition tables of its
// drives. The new inventory follows from the kernel's events.
func (v *vmManager) rereadTables() {
	v.mu.Lock()
	cfg := v.cfg
	v.mu.Unlock()
	if cfg == nil {
		return
	}
	for _, d := range cfg.Disks {
		run(context.Background(), "blockdev", "--rereadpt", d.Path)
	}
}
