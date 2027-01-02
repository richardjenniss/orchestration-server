// orchd is the orchestration server. "orchd serve" runs it, "orchd console"
// shows the welcome dialog on the server's own screen.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/server"
)

func main() {
	log.SetFlags(0)
	if filepath.Base(os.Args[0]) == "drive-image" { // a link to this program, for backups of the server's own drives
		if err := agent.DriveImage(os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "vm-stop" { // systemd stops a VM of the server with this, before the server turns off
		if err := agent.StopVM(os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: orchd serve|console|version [options]")
		os.Exit(2)
	}
	var c server.Config
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	fs.StringVar(&c.Socket, "socket", "/run/orchd.sock", "local control socket")
	fs.StringVar(&c.DataDir, "data", "/var/lib/orchestration", "save area")
	fs.StringVar(&c.BootDir, "boot", "", "client boot images, if not those of the medium that this server runs from")
	fs.StringVar(&c.AddDir, "additions", "/usr/local/share/orchestration/client", "drivers and programs that clients load when they need them")
	fs.StringVar(&c.WinAgent, "winagent", "/usr/local/share/orchestration/orch-agent.exe", "agent for Windows PCs")
	fs.StringVar(&c.NFSen, "nfsen", "/usr/local/share/orchestration/nfsen-ng.tar.gz", "archive with nfsen-ng, for the NetFlow server")
	fs.StringVar(&c.NodeRED, "nodered", "/usr/local/share/orchestration/node-red.tar.gz", "archive with Node-RED and Node.js, for the Node-RED service")
	fs.StringVar(&c.SignIn, "signin", "/usr/local/share/orchestration/orch-signin", "program that checks people with the LDAP server, for services")
	fs.StringVar(&c.LinuxAgent, "linuxagent", "/usr/local/share/orchestration/orch-linux-agent", "agent for Linux that this server installs")
	fs.StringVar(&c.TFTPDir, "tftp", "/srv/tftp", "TFTP directory")
	fs.StringVar(&c.StorageDir, "storage", "/srv/storage", "where ISO storages are mounted")
	fs.StringVar(&c.HTTPAddr, "http", ":80", "address for boot files")
	fs.StringVar(&c.HTTPSAddr, "https", ":443", "address for the web interface")
	fs.BoolVar(&c.Dev, "dev", false, "development: don't change this machine")
	fs.StringVar(&c.Root, "root", "", "development: write system configuration below this directory")
	fs.Parse(os.Args[2:])
	if c.Dev && c.Root == "" {
		log.Fatal("-dev needs -root")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch os.Args[1] {
	case "serve":
		s, err := server.New(c)
		if err == nil {
			err = s.Run(ctx)
		}
		if err != nil {
			log.Fatal(err)
		}
	case "console":
		stop() // the dialog waits for keys, so let signals end it directly
		server.Console(c.Socket)
	case "version":
		fmt.Println(server.Version)
	default:
		log.Fatalf("unknown command %q", os.Args[1])
	}
}
