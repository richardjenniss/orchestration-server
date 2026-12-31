// orch-agent runs on every client the orchestration server boots.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/richardjenniss/orchestration-server/internal/agent"
)

func main() {
	log.SetFlags(0)
	if filepath.Base(os.Args[0]) == "drive-image" { // a link to this program, for backup commands
		if err := agent.DriveImage(os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	cmdline := flag.String("cmdline", "/proc/cmdline", "file with the boot parameters")
	runDir := flag.String("run", "/run/orch", "working directory")
	screen := flag.String("screen", "/dev/tty1", "terminal for messages, empty for none")
	netDir := flag.String("netdir", "/run/systemd/network", "where netsetup writes")
	flag.Parse()
	b, err := os.ReadFile(*cmdline)
	if err != nil {
		log.Fatal(err)
	}
	boot := agent.ParseCmdline(string(b))
	if flag.Arg(0) == "netsetup" {
		if err := agent.NetSetup(boot, *netDir); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := agent.New(boot, *runDir, *screen)
	if err == nil {
		err = a.Run(ctx)
	}
	if err != nil {
		log.Fatal(err)
	}
}
