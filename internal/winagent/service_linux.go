package winagent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/richardjenniss/orchestration-server/internal/netrate"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The same agent runs on Linux that this server installed, as a systemd service.

const (
	linuxProgram = "/usr/local/sbin/" + proto.LinuxAgentFile
	linuxDir     = "/var/lib/" + proto.LinuxAgentFile
	linuxUnit    = "/etc/systemd/system/" + proto.LinuxAgentFile + ".service"
	linuxWants   = "/etc/systemd/system/multi-user.target.wants/" + proto.LinuxAgentFile + ".service"
)

const unitFile = `[Unit]
Description=Orchestration Agent
Documentation=https://github.com/richardjenniss/orchestration-server
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=` + linuxProgram + ` run
Restart=always
RestartSec=3
UMask=0077

[Install]
WantedBy=multi-user.target
`

// Main is the whole program on Linux.
func Main() {
	what := ""
	if len(os.Args) > 1 {
		what = os.Args[1]
	}
	var err error
	switch what {
	case "run":
		err = serve()
	case "install":
		if err = install(); err == nil {
			fmt.Println("The Orchestration Agent was set up. This computer now appears in the list of clients.")
		}
	case "uninstall":
		if err = uninstall(); err == nil {
			fmt.Println("The Orchestration Agent was removed.")
		}
	case filesArg: // started by the service, see transfer_linux.go
		err = serveFiles(os.Args[2:])
	case trayArg: // started by the desktop, see tray_linux.go
		err = showTray()
	case "about":
		aboutCommand()
	case "diagnostics":
		err = diagCommand()
	case "version":
		fmt.Println(Version)
	default:
		fmt.Fprintf(os.Stderr, "Orchestration Agent %s\n\n  %[2]s install       set it up, with a program from your server\n  %[2]s uninstall     remove it from this computer\n  %[2]s about         show its version and its server\n  %[2]s diagnostics   show the state of this computer, for finding faults\n", Version, proto.LinuxAgentFile)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	log.SetFlags(0) // the journal has the time
	log.Printf("agent %s starts", Version)
	os.Remove(linuxProgram + ".old")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	a, err := newAgent(linuxDir, linuxProgram, &linuxPC{dir: linuxDir, net: netrate.New()})
	if err != nil {
		return err
	}
	if err := setupDesktop("/"); err != nil {
		log.Print("desktop: ", err)
	}
	go func() {
		if err := a.serveDesktops(ctx); err != nil {
			log.Print("desktop: ", err)
		}
	}()
	if err = a.Run(ctx); errors.Is(err, errUpdated) {
		log.Print(err) // systemd starts the new one
		return nil
	}
	return err
}

// InstallInto sets the agent up in a system that is not running, below root.
func InstallInto(root string, program []byte, c *proto.WinAgentConfig) error {
	if err := checkConfig(c); err != nil {
		return err
	}
	in := func(p string) string { return filepath.Join(root, p) }
	if err := os.MkdirAll(in(linuxDir), 0o700); err != nil {
		return err
	}
	if err := writeJSON(configPath(in(linuxDir)), c); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(in(linuxProgram)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(in(linuxProgram), program, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(in(linuxWants)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(in(linuxUnit), []byte(unitFile), 0o644); err != nil {
		return err
	}
	// The installer's own umask must not take away what the service needs.
	err := errors.Join(os.Chmod(in(linuxProgram), 0o755), os.Chmod(in(linuxUnit), 0o644), os.Chmod(in(linuxDir), 0o700))
	os.Remove(in(linuxWants))
	return errors.Join(err, os.Symlink(linuxUnit, in(linuxWants)))
}

// install sets the agent up on a Linux that runs. The server has added its
// address to this program.
func install() error {
	if os.Geteuid() != 0 {
		return errors.New("run this as root, with sudo")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return errors.New("this Linux does not use systemd, which starts the agent")
	}
	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return err
	}
	program, c, err := splitConfig(self)
	if err != nil {
		return err
	}
	if c == nil {
		return errors.New("this program does not know your server. Use the command that the server shows under Linux")
	}
	unit := proto.LinuxAgentFile + ".service"
	exec.Command("systemctl", "stop", unit).Run() // an earlier one
	os.Remove(linuxProgram)
	if err := InstallInto("/", program, c); err != nil {
		return err
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", "--quiet", unit}, {"restart", unit}} {
		if out, err := exec.Command("systemctl", a...).CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
	}
	return nil
}

func uninstall() error {
	if os.Geteuid() != 0 {
		return errors.New("run this as root, with sudo")
	}
	unit := proto.LinuxAgentFile + ".service"
	if out, err := exec.Command("systemctl", "disable", "--now", unit).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	err := errors.Join(os.Remove(linuxUnit), os.RemoveAll(linuxDir), os.Remove(linuxProgram))
	removeDesktop()
	exec.Command("systemctl", "daemon-reload").Run()
	return err
}
