package agent

import (
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// What is read through a device of the client shows the names of the VM's disk.
func TestRenameDisk(t *testing.T) {
	for dev, parts := range map[string][2]string{"/dev/nbd1": {"/dev/nbd1p1", "/dev/nbd1p12"}, "/dev/sda": {"/dev/sda1", "/dev/sda12"}, "/dev/nvme0n1": {"/dev/nvme0n1p1", "/dev/nvme0n1p12"}} {
		r := &proto.Record{Volumes: []proto.WinVolume{{Path: parts[0]}, {Path: parts[1]}, {Path: dev}}, Windows: []proto.Windows{{Volume: parts[1]}}, Notes: []string{parts[1] + " could not be read"}}
		renameDisk(r, []block{{Path: dev, Children: []block{{Path: parts[0]}, {Path: parts[1]}}}}, dev, "disk0")
		if r.Volumes[0].Path != "disk0p1" || r.Volumes[1].Path != "disk0p12" || r.Volumes[2].Path != "disk0" || r.Windows[0].Volume != "disk0p12" || r.Notes[0] != "disk0p12 could not be read" {
			t.Errorf("%s: %+v", dev, r)
		}
	}
}
