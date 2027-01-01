package proto

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// MountCommand builds the command that mounts an NFS or Windows share. mode is
// "ro" or "rw". The password travels in a private file, not on the command line.
// soft makes a dead server return errors instead of blocking forever.
func MountCommand(ctx context.Context, s ISOSource, dir, mode string, soft bool) (*exec.Cmd, func(), error) {
	nfs, cifs := "", ""
	if soft {
		nfs, cifs = ",soft,timeo=50,retrans=2", ",soft"
	}
	return mountCommand(ctx, s, dir, mode, nfs, cifs)
}

// MountDisks mounts a share for the disks of a VM. After half a minute without
// an answer QEMU gets an error and halts the VM, until the share is back.
func MountDisks(ctx context.Context, s ISOSource, dir, mode string) (*exec.Cmd, func(), error) {
	// Locks on a Windows share would keep QEMU from its own file, so they stay on the client.
	return mountCommand(ctx, s, dir, mode, ",soft,timeo=50,retrans=2", ",soft,nobrl,echo_interval=10")
}

// MountContainers mounts a share for the disks of containers. Nothing can halt
// those like a VM, so whatever they read or write waits until the share is back.
func MountContainers(ctx context.Context, s ISOSource, dir, mode string) (*exec.Cmd, func(), error) {
	return mountCommand(ctx, s, dir, mode, ",hard,timeo=50,retry=0", ",hard,nobrl,echo_interval=10")
}

func mountCommand(ctx context.Context, s ISOSource, dir, mode, nfsOptions, cifsOptions string) (*exec.Cmd, func(), error) {
	nop := func() {}
	switch s.Kind {
	case "nfs":
		o := mode + ",nosuid,nodev,noexec,nolock" + nfsOptions
		return exec.CommandContext(ctx, "mount", "-t", "nfs", "-o", o, "--", s.Server+":"+s.Share, dir), nop, nil
	case "cifs":
		f, err := os.CreateTemp("/run", ".orch-cifs-*") // created with mode 0600
		if err != nil {
			return nil, nop, err
		}
		cleanup := func() { os.Remove(f.Name()) }
		// Windows refuses to attach a VHDX file that has the sparse flag. With
		// nosparse, Linux never sets it.
		o := mode + ",nosuid,nodev,noexec,iocharset=utf8,nosparse,credentials=" + f.Name()
		if s.User == "" {
			o = mode + ",nosuid,nodev,noexec,iocharset=utf8,nosparse,guest"
		}
		fmt.Fprintf(f, "username=%s\npassword=%s\n", s.User, s.Password)
		if s.Domain != "" {
			fmt.Fprintf(f, "domain=%s\n", s.Domain)
		}
		if err := f.Close(); err != nil {
			cleanup()
			return nil, nop, err
		}
		if s.Version != "" {
			o += ",vers=" + s.Version
		}
		o += cifsOptions
		return exec.CommandContext(ctx, "mount", "-t", "cifs", "-o", o, "--", "//"+s.Server+"/"+strings.TrimPrefix(s.Share, "/"), dir), cleanup, nil
	}
	return nil, nop, fmt.Errorf("can't mount storage of type %q", s.Kind)
}
