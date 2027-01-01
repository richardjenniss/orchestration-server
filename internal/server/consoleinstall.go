package server

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// The part of the console dialog that installs the server on a local drive.

func gb(n uint64) string { return fmt.Sprintf("%.0f GB", float64(n)/1e9) }

func (t *InstallTarget) name() string {
	s := t.Model
	if s == "" {
		s = "Drive"
	}
	s += ", " + gb(t.Size)
	if t.USB {
		s += ", USB"
	}
	return s + " (" + t.Device + ")"
}

func (c *console) install(v *stateView) {
	if v.Host.System.Installed {
		say("This server runs from a local drive already.")
		return
	}
	var in installView
	if err := c.call("GET", "/api/install", nil, &in); err != nil {
		say(err.Error())
		return
	}
	if in.Task.State != "running" {
		if !c.chooseInstall(in.Targets) {
			return
		}
	}
	task := c.watchInstall()
	if task.State == "failed" {
		say("The installation failed: " + task.Error + ".\n\nThis server goes on running from its USB drive or disc.")
		return
	}
	say("The server is installed.\n\nNow take out the USB drive or disc that it was started from. Press Enter when it is out, and the server restarts from its local drive.\n\nKeep the USB drive. It can repair the installed server later.")
	if err := c.call("POST", "/api/server/reboot", nil, nil); err != nil {
		say(err.Error())
		return
	}
	time.Sleep(time.Minute)
}

func (c *console) chooseInstall(all []InstallTarget) bool {
	args := []string{"--notags", "--menu", "Install the server permanently on which drive?\n\nIts settings move along, and afterwards it starts without the USB drive.", "0", "76", "0"}
	ok, blocked := map[string]*InstallTarget{}, ""
	for i := range all {
		t := &all[i]
		if t.Blocked != "" {
			blocked += "\n  " + t.name() + ": " + t.Blocked
			continue
		}
		label := t.name()
		if t.Installed {
			label += "  - has an installed server"
		}
		ok[t.Device] = t
		args = append(args, t.Device, label)
	}
	if len(ok) == 0 {
		if blocked != "" {
			blocked = "\n\nThese can't be used:" + blocked
		}
		say("No drive was found that the server can be installed on. It needs a drive of at least 18 GB." + blocked)
		return false
	}
	dev, chosen := dialog(args...)
	if !chosen {
		return false
	}
	t := ok[dev]
	req := installRequest{Device: t.Device, Model: t.Model, Serial: t.Serial, Size: t.Size}
	if t.Installed {
		k, chosen := dialog("--notags", "--menu", "There is an installed server on "+t.name()+".", "0", "76", "2",
			"repair", "Repair it: new system files, its settings and storage stay",
			"erase", "Erase the drive and install this server on it")
		if !chosen {
			return false
		}
		req.Keep = k == "repair"
	}
	if req.Keep {
		if _, yes := dialog("--yesno", "Repair the server on "+t.name()+"?\n\nIt gets the system of this USB drive, version "+Version+". The settings on the local drive stay. Those on this USB drive are not used.", "0", "74"); !yes {
			return false
		}
	} else {
		if t.Rest >= minRest {
			if _, req.Storage = dialog("--yesno", fmt.Sprintf("The system needs about 18 GB. Use the other %s of this drive as storage for ISO files, backups and root images?\n\nTip: keep backups on another drive too, so that one failed drive doesn't take both.", gb(t.Rest)), "0", "74"); !req.Storage {
				if _, yes := dialog("--yesno", "The rest of the drive stays free. You can use it later on the Storage page of the web interface.\n\nContinue?", "0", "74"); !yes {
					return false
				}
			}
		}
		what := "No partitions were found on it."
		if t.Parts > 0 {
			what = fmt.Sprintf("It has %d partitions now. ALL of them are lost.", t.Parts)
		}
		serial := t.Serial
		if serial == "" {
			serial = "none"
		}
		if _, yes := dialog("--defaultno", "--yes-button", "Erase and install", "--no-button", "Cancel", "--yesno",
			"EVERYTHING on this drive is erased:\n\n  "+t.name()+"\n  Serial number "+serial+"\n\n"+what, "0", "74"); !yes {
			return false
		}
	}
	if err := c.call("POST", "/api/install", req, nil); err != nil {
		say(err.Error())
		return false
	}
	return true
}

// watchInstall shows the progress until the end.
func (c *console) watchInstall() progressView {
	cmd := exec.Command("whiptail", "--title", consoleTitle, "--gauge", "Installing the server", "9", "70", "0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	pipe, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	shown := err == nil
	for {
		var v installView
		if err := c.call("GET", "/api/install", nil, &v); err == nil {
			if v.Task.State != "running" {
				if shown {
					pipe.Close()
					cmd.Wait()
				}
				return v.Task
			}
			if shown {
				fmt.Fprintf(pipe, "XXX\n%s\n%s\nXXX\n", strconv.Itoa(int(v.Task.Percent)), v.Task.Step)
			}
		}
		time.Sleep(700 * time.Millisecond)
	}
}
