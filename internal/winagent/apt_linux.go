package winagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Packages and updates with apt, for Debian, Ubuntu and their relatives.

var errNoApt = errors.New("this Linux does not use apt. Packages and updates from here are for Debian, Ubuntu and systems based on them. Use a command instead")

// Questions are answered with the default, and changed configuration files stay.
var aptOptions = []string{"-y", "-q", "-o", "DPkg::Lock::Timeout=600", "-o", "Dpkg::Use-Pty=0", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}

var aptEnv = []string{"HOME=/root", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "DEBIAN_FRONTEND=noninteractive", "APT_LISTCHANGES_FRONTEND=none", "NEEDRESTART_MODE=a",
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}

func (l *linuxPC) apt(ctx context.Context, line func(string), args ...string) error {
	return l.aptWith(ctx, line, "apt-get", append(append([]string{}, aptOptions...), args...)...)
}

// aptProgress is apt with lines about its progress between the others. They need
// a channel of their own: apt closes it for the scripts of the packages, and a
// script that can't print fails.
func (l *linuxPC) aptProgress(ctx context.Context, line func(string), args ...string) error {
	return l.aptWith(ctx, line, "/bin/sh", append(append([]string{"-c", `exec apt-get "$@" 3>&1`, "sh", "-o", "APT::Status-Fd=3"}, aptOptions...), args...)...)
}

func (l *linuxPC) aptWith(ctx context.Context, line func(string), name string, args ...string) error {
	code, err := l.run(ctx, aptEnv, line, name, args...)
	if err == nil && code != 0 {
		err = fmt.Errorf("apt-get ended with exit code %d", code)
	}
	return err
}

// aptSources counts how many package sources answered, and keeps what the others said.
type aptSources struct {
	good int
	bad  []string
}

func (a *aptSources) line(l string) {
	l = strings.TrimSpace(l)
	switch {
	case strings.Contains(l, "cdrom:"): // left over from an installation from a disc
	case strings.HasPrefix(l, "Hit:"), strings.HasPrefix(l, "Get:"):
		a.good++
	case strings.HasPrefix(l, "E: "), strings.HasPrefix(l, "W: Failed to fetch"):
		a.bad = append(a.bad, l[3:])
	}
}

func (a *aptSources) err(err error) error {
	switch {
	case a.good > 0 && err == nil:
		return nil // one broken source does not keep the others from working
	case len(a.bad) > 0:
		return fmt.Errorf("the package sources could not be read. Check that this PC reaches the internet. The first problem: %s", a.bad[0])
	case err != nil:
		return err
	}
	return errors.New("this PC has no package sources. Add some in /etc/apt/sources.list.d")
}

// readSources gets the newest lists of packages. It lasts for a while.
func (l *linuxPC) readSources(ctx context.Context, force bool) error {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return errNoApt
	}
	if !force && time.Since(l.sourcesAt) < 30*time.Minute {
		return nil
	}
	l.run(ctx, aptEnv, func(string) {}, "dpkg", "--configure", "-a") // after a power cut in the middle of an installation
	var a aptSources
	if err := a.err(l.apt(ctx, a.line, "update")); err != nil {
		return err
	}
	l.sourcesAt = time.Now()
	return nil
}

// debVersion is the installed version, or empty.
func debVersion(name string) string {
	out, err := exec.Command("dpkg-query", "-W", "-f", "${db:Status-Status} ${Version}\n", name).Output()
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(string(out), "\n")
	v, _ := strings.CutPrefix(first, "installed ")
	if v == first {
		return ""
	}
	return v
}

// installPackage is for the list of a job. Canceling waits for the package that
// is being installed, because a half-installed one needs repair.
func (l *linuxPC) installPackage(ctx context.Context, p proto.WinPackage) (detail, output string, err error) {
	if err := l.readSources(ctx, false); err != nil {
		return "", "", err
	}
	out := &tail{max: itemOutput}
	before := debVersion(p.ID)
	err = l.apt(context.WithoutCancel(ctx), out.add, "install", "--", p.ID)
	after := debVersion(p.ID)
	switch {
	case err != nil && strings.Contains(out.String(), "Unable to locate package"), err != nil && strings.Contains(out.String(), "has no installation candidate"):
		return "", out.String(), errors.New("the package sources of this PC have no package with this name")
	case err != nil:
		return "", out.String(), err
	case after == "": // the name of a group of packages
		return "Installed", out.String(), nil
	case before == after:
		return "Already installed, version " + after, out.String(), nil
	case before != "":
		return fmt.Sprintf("Updated from %s to %s", before, after), out.String(), nil
	}
	return "Installed, version " + after, out.String(), nil
}

var aptInstRE = regexp.MustCompile(`^Inst (\S+)(?: \[([^\]]*)\])? \((\S+)`)

// aptPlan reads what apt would do.
func aptPlan(l string) *proto.WinItem {
	m := aptInstRE.FindStringSubmatch(l)
	if m == nil {
		return nil
	}
	x := &proto.WinItem{ID: m[1], Name: m[1], State: proto.JobWaiting, Detail: fmt.Sprintf("From %s to %s", m[2], m[3])}
	if m[2] == "" {
		x.Detail = "New, version " + m[3]
	}
	return x
}

var upgrade = []string{"upgrade", "--with-new-pkgs"} // new kernels are new packages. Nothing is removed

var aptProgressRE = regexp.MustCompile(`^(dl|pm)status:.*?:([0-9.]+):`)

func (l *linuxPC) updates(ctx context.Context, r *jobRunner, o proto.WinUpdateOptions) error {
	step := func(t string) { r.set(false, func(s *proto.WinJobStatus) { s.Step = t }) }
	step("Looking for updates")
	if err := l.readSources(ctx, true); err != nil {
		return err
	}
	var items []proto.WinItem
	target := map[string]string{}
	if err := l.apt(ctx, func(t string) {
		if x := aptPlan(t); x != nil {
			target[x.ID] = aptInstRE.FindStringSubmatch(t)[3]
			if o.CheckOnly {
				x.State = proto.JobSkipped
			}
			items = append(items, *x)
		}
	}, append([]string{"-s"}, upgrade...)...); err != nil {
		return err
	}
	r.set(true, func(s *proto.WinJobStatus) { s.Items = items })
	if o.CheckOnly {
		return nil
	}
	if len(items) > 0 {
		out := &tail{max: itemOutput}
		line := func(what string) func(string) {
			return func(t string) {
				if m := aptProgressRE.FindStringSubmatch(t); m != nil {
					whole, _, _ := strings.Cut(m[2], ".")
					step(fmt.Sprintf("%s %d updates, %s%%", what, len(items), whole))
				} else if !strings.HasPrefix(t, "pmconffile:") {
					out.add(t)
				}
			}
		}
		if err := l.aptProgress(ctx, line("Downloading"), append([]string{"-d"}, upgrade...)...); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("the updates could not be downloaded. %s", lastLine(out.String()))
		}
		err := l.aptProgress(context.WithoutCancel(ctx), line("Installing"), upgrade...)
		failed := 0
		r.set(true, func(s *proto.WinJobStatus) {
			for i := range s.Items {
				x := &s.Items[i]
				name, _, _ := strings.Cut(x.ID, ":")
				if x.State = proto.JobPassed; debVersion(x.ID) != target[x.ID] && debVersion(name) != target[x.ID] {
					x.State = proto.JobFailed
					if failed++; failed == 1 {
						x.Output = out.String() // apt installs all of them in one go
					}
				}
			}
		})
		if err != nil {
			return fmt.Errorf("%d of %d updates were not installed. %s", failed, len(items), lastLine(out.String()))
		}
		if failed > 0 {
			return fmt.Errorf("%d of %d updates were not installed", failed, len(items))
		}
	}
	if l.status().RestartNeeded {
		how, err := r.restartAfterUpdates(o)
		r.set(false, func(s *proto.WinJobStatus) { s.Restart = how })
		if err != nil {
			return fmt.Errorf("the restart could not be arranged: %w", err)
		}
	}
	return nil
}

// lastLine is the last error that apt printed.
func lastLine(out string) string {
	l := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(l) - 1; i >= 0; i-- {
		if s, ok := strings.CutPrefix(l[i], "E: "); ok {
			return s
		}
	}
	return l[len(l)-1]
}

// newKernel tells that another kernel was installed after this start. Debian
// says so itself only with certain packages.
func newKernel(boot, running string, started time.Time) bool {
	l, _ := filepath.Glob(filepath.Join(boot, "initrd.img-*"))
	for _, p := range l {
		v := strings.TrimPrefix(filepath.Base(p), "initrd.img-")
		fi, err := os.Stat(p)
		if _, e := os.Stat(filepath.Join(boot, "vmlinuz-"+v)); err == nil && e == nil && v != running && fi.ModTime().After(started) {
			return true
		}
	}
	return false
}
