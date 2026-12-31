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
	nop := func() {}
	switch s.Kind {
	case "nfs":
		o := mode + ",nosuid,nodev,noexec,nolock"
		if soft {
			o += ",soft,timeo=50,retrans=2"
		}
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
		if soft {
			o += ",soft"
		}
		return exec.CommandContext(ctx, "mount", "-t", "cifs", "-o", o, "--", "//"+s.Server+"/"+strings.TrimPrefix(s.Share, "/"), dir), cleanup, nil
	}
	return nil, nop, fmt.Errorf("can't mount storage of type %q", s.Kind)
}
