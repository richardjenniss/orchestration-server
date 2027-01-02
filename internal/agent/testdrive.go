package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// sparePort is a place in the VM where a device can be added while it runs.
// It comes last, so that the other devices keep their places.
func sparePort() []string {
	return []string{"-device", jsonArg(obj{"driver": "pcie-root-port", "id": "spare", "chassis": 20, "slot": 20, "io-reserve": 4096})}
}

// testDrive adds a small empty VirtIO drive to the running VM, or takes it out.
func (v *vmManager) testDrive(ctx context.Context, on bool) error {
	q, err := v.conn()
	if err != nil {
		return err
	}
	const node, dev = "testdriven", "testdrive"
	gone := func() error {
		var err error
		for range 40 { // Windows has to let go of it first
			if _, err = q.call(ctx, "blockdev-del", obj{"node-name": node}); err == nil {
				os.Remove(v.file("testdrive.img"))
				return nil
			}
			time.Sleep(500 * time.Millisecond)
		}
		return fmt.Errorf("Windows did not release the test drive. It is gone after the next start of the VM: %w", err)
	}
	if !on {
		if _, err := q.call(ctx, "device_del", obj{"id": dev}); err != nil {
			return err
		}
		return gone()
	}
	p := v.file("testdrive.img")
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	err = errors.Join(f.Truncate(64<<20), f.Close())
	if err == nil {
		_, err = q.call(ctx, "blockdev-add", obj{"driver": "raw", "node-name": node, "file": obj{"driver": "file", "filename": p}})
	}
	if err != nil {
		os.Remove(p)
		return err
	}
	// QEMU gives a drive in this place another device ID than the real drives,
	// unless it is told to keep the old interface. Windows can only start from
	// a kind of device that it has used before.
	if _, err := q.call(ctx, "device_add", obj{"driver": "virtio-blk-pci", "id": dev, "bus": "spare", "drive": node, "disable-legacy": "off"}); err != nil {
		gone()
		return fmt.Errorf("the test drive could not be added. Shut the VM down, start it again, and try once more: %w", err)
	}
	return nil
}
