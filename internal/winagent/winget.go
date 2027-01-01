package winagent

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// winget's exit codes that need more than its number. The list is in
// doc/windows/package-manager/winget/returnCodes.md of microsoft/winget-cli.
const (
	wgManifestVersion   = 0x8A150007
	wgIndexVersion      = 0x8A150009
	wgDownloadFailed    = 0x8A150008
	wgSourceMissing     = 0x8A15000F
	wgNoInstaller       = 0x8A150010
	wgHashMismatch      = 0x8A150011
	wgNotFound          = 0x8A150014
	wgNoManifest        = 0x8A150017
	wgUpToDate          = 0x8A15002B
	wgSourceOpen        = 0x8A150045
	wgSourcesOpen       = 0x8A15004B
	wgProhibitsElevated = 0x8A150056
	wgAlreadyInstalled  = 0x8A150061
	wgInUse             = 0x8A150101
	wgOtherInstall      = 0x8A150102
	wgDiskFull          = 0x8A150105
	wgNoNetwork         = 0x8A150107
	wgRestartToFinish   = 0x8A150109
	wgRestartFirst      = 0x8A15010A
	wgRestartStarted    = 0x8A15010B
	wgOtherVersion      = 0x8A15010D
	wgNewerInstalled    = 0x8A15010E
	wgPolicy            = 0x8A15003A
	dllNotFound         = 0xC0000135
)

var wingetErrors = map[uint32]string{
	wgDownloadFailed:    "The installer could not be downloaded",
	wgNoInstaller:       "This package has no installer for this PC",
	wgHashMismatch:      "The downloaded installer is not the one that winget expects. Its maker may have just released a new version",
	wgNotFound:          "winget knows no package with this ID",
	wgNoManifest:        "winget knows no such version of this package",
	wgSourceMissing:     "The list of packages could not be read. Check that this PC reaches the internet",
	wgSourceOpen:        "The list of packages could not be read. Check that this PC reaches the internet",
	wgSourcesOpen:       "The list of packages could not be read. Check that this PC reaches the internet",
	wgProhibitsElevated: "This package refuses to be installed by an administrator, so it can only be installed by the person who uses it",
	wgInUse:             "The program is running. Close it and try again",
	wgOtherInstall:      "Another installation is running on this PC. Try again later",
	wgDiskFull:          "The drive of this PC is full",
	wgNoNetwork:         "The installer needs the internet, and this PC does not reach it",
	wgRestartFirst:      "The PC must restart before this can be installed",
	wgPolicy:            "A group policy on this PC forbids it",
	dllNotFound:         "winget can't start on this PC, because a Windows component is missing",
}

var basePath = os.Getenv("PATH")

const onlyForUser = "This package only installs for the person who uses it, not for the whole PC"

// getWinget brings winget to a PC that has none, or one that is too old.
//
//go:embed winget.ps1
var getWinget string

// packager is a machine with its own way to install packages and updates
// instead of winget and Windows Update.
type packager interface {
	installPackage(ctx context.Context, p proto.WinPackage) (detail, output string, err error)
	updates(ctx context.Context, r *jobRunner, o proto.WinUpdateOptions) error
}

func (r *jobRunner) software(ctx context.Context, j proto.WinJob) error {
	renewed := false
	renew := func() error {
		renewed = true
		r.set(false, func(s *proto.WinJobStatus) { s.Step = "Installing winget" })
		out := &tail{max: itemOutput}
		code, err := r.powershell(ctx, nil, getWinget, out.add)
		if err == nil && code != 0 {
			err = errors.New(strings.TrimSpace(out.String()))
		}
		return err
	}
	missing := func() error {
		if exe, _ := r.m.wingetPath(); exe != "" {
			return nil
		}
		if renewed {
			return errors.New("this PC has no winget, and it could not be installed")
		}
		if err := renew(); err != nil {
			return fmt.Errorf("this PC has no winget, and it could not be installed: %w", err)
		}
		if exe, _ := r.m.wingetPath(); exe == "" {
			return errors.New("this PC has no winget, and it could not be installed")
		}
		return nil
	}
	failed, restart := 0, false
	for i, p := range j.Packages {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if st := r.status().Items[i].State; st != proto.JobWaiting {
			if st == proto.JobFailed {
				failed++
			}
			continue // done before a restart
		}
		r.set(true, func(s *proto.WinJobStatus) {
			s.Items[i].State = proto.JobRunning
			s.Step = fmt.Sprintf("Installing %s (%d of %d)", p.Name, i+1, len(j.Packages))
		})
		var detail, out string
		var code uint32
		var err error
		if len(p.Files) > 0 {
			var again bool
			detail, out, again, err = r.installFiles(ctx, p, fmt.Sprintf("%s (%d of %d)", p.Name, i+1, len(j.Packages)))
			restart = restart || again
		} else if m, ok := r.m.(packager); ok {
			detail, out, err = m.installPackage(ctx, p)
		} else if err = missing(); err == nil {
			detail, out, code, err = r.install(ctx, p)
			if tooOld(code) && !renewed && ctx.Err() == nil {
				if e := renew(); e == nil {
					detail, out, code, err = r.install(ctx, p)
				} else {
					out += "\nwinget could not be updated: " + e.Error()
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failed++
		}
		r.set(true, func(s *proto.WinJobStatus) {
			x := &s.Items[i]
			x.State, x.Detail, x.Output = proto.JobPassed, detail, out
			if err != nil {
				x.State, x.Detail = proto.JobFailed, err.Error()
			}
		})
	}
	if restart {
		// This comes before the job ends, so that the outcome includes it.
		how, err := r.restartAfterUpdates(proto.WinUpdateOptions{Restart: j.Restart})
		r.set(false, func(s *proto.WinJobStatus) { s.Restart = how })
		if err != nil {
			return fmt.Errorf("the restart could not be arranged: %w", err)
		}
	}
	switch {
	case failed == 0:
		return nil
	case len(j.Packages) == 1:
		return errors.New("the package was not installed")
	default:
		return fmt.Errorf("%d of %d packages were not installed", failed, len(j.Packages))
	}
}

func tooOld(code uint32) bool {
	switch code {
	case wgManifestVersion, wgIndexVersion, wgSourceMissing, wgSourceOpen, wgSourcesOpen, dllNotFound:
		return true
	}
	return false
}

// install runs winget for one package. The agent runs as the system account,
// for which "install for the current user" would put a program where nobody
// can use it. So it asks for an installer for the whole PC first. Many
// packages don't say what theirs is. Those are installed without the
// question, and the agent then looks at where the program went.
func (r *jobRunner) install(ctx context.Context, p proto.WinPackage) (detail, output string, code uint32, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	exe, path := r.m.wingetPath()
	args := []string{"install", "--id", p.ID, "--exact", "--source", "winget", "--silent",
		"--accept-package-agreements", "--accept-source-agreements", "--disable-interactivity"}
	if p.Version != "" {
		args = append(args, "--version", p.Version)
	}
	var env []string
	if len(path) > 0 {
		env = []string{"PATH=" + strings.Join(path, ";") + ";" + basePath}
	}
	out := &tail{max: itemOutput}
	run := func(extra ...string) error {
		c, err := r.m.run(ctx, env, func(l string) {
			if l = cleanLine(l); l != "" {
				out.add(l)
			}
		}, exe, append(append([]string{}, args...), extra...)...)
		code = uint32(c)
		return err
	}
	if err := run("--scope", "machine"); err != nil {
		return "", out.String(), code, err
	}
	if code == wgNoInstaller {
		out = &tail{max: itemOutput}
		before := r.m.userApps()
		if err := run(); err != nil {
			return "", out.String(), code, err
		}
		if code == 0 {
			for k := range r.m.userApps() {
				if !before[k] {
					// Take it away again. Nobody could use or remove it.
					r.m.run(ctx, env, func(string) {}, exe, "uninstall", "--id", p.ID, "--exact", "--silent", "--accept-source-agreements", "--disable-interactivity")
					return "", out.String(), code, errors.New(onlyForUser)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return "", out.String(), code, errors.New("the installation took longer than two hours and was stopped")
	}
	detail, err = wingetResult(code)
	return detail, out.String(), code, err
}

func wingetResult(code uint32) (string, error) {
	switch code {
	case 0:
		return "Installed", nil
	case wgUpToDate, wgAlreadyInstalled, wgOtherVersion, wgNewerInstalled:
		return "Already installed", nil
	case wgRestartToFinish, wgRestartStarted:
		return "Installed. The PC must restart to finish", nil
	}
	if s := wingetErrors[code]; s != "" {
		return "", errors.New(s)
	}
	if code>>16 == 0x8A15 || code > 0xFFFF {
		return "", fmt.Errorf("winget reported error 0x%08X", code)
	}
	return "", fmt.Errorf("the installer ended with exit code %d", code)
}

// cleanLine drops the progress bars and the spinning line.
func cleanLine(l string) string {
	l = strings.TrimSpace(l)
	if strings.ContainsAny(l, "█▒") || strings.Trim(l, `-\|/ `) == "" {
		return ""
	}
	return l
}
