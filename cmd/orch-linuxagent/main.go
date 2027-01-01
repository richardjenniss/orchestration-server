//go:build linux

// orch-linuxagent is the agent for clients on which this server installed
// Linux. The same program also works in the Debian installer.
package main

import (
	"fmt"
	"log"
	"os"

	"github.com/richardjenniss/orchestration-server/internal/debinst"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) == 3 && os.Args[1] == "installer" {
		if err := debinst.Installer(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	winagent.Main()
}
