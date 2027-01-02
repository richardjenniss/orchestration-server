package winagent

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const (
	serviceName  = "OrchestrationAgent"
	displayName  = proto.WinAgentName
	uninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\OrchestrationAgent`
)

func programDir() string  { return filepath.Join(os.Getenv("ProgramFiles"), displayName) }
func dataDir() string     { return filepath.Join(os.Getenv("ProgramData"), displayName) }
func programPath() string { return filepath.Join(programDir(), proto.WinAgentFile) }

const usage = `Orchestration Agent %s

  orch-agent install     set up the agent on this PC, or update it
  orch-agent uninstall   remove it

`

// Main is the whole program: the service, and its setup.
func Main() {
	if is, _ := svc.IsWindowsService(); is {
		if err := svc.Run(serviceName, service{}); err != nil {
			os.Exit(1)
		}
		return
	}
	fs := flag.NewFlagSet("orch-agent", flag.ExitOnError)
	fs.Usage = func() { fmt.Printf(usage, Version) }
	config := fs.String("config", "", "file with the configuration")
	later := fs.Bool("later", false, "start with the next start of Windows")
	pause := fs.Bool("pause", false, "wait for a key at the end")
	what := ""
	args := os.Args[1:]
	if len(args) > 0 {
		what, args = args[0], args[1:]
	} else {
		// Somebody opened the file in the Explorer.
		what, *pause = "install", true
	}
	fs.Parse(args)
	if (what == "install" || what == "uninstall") && !windows.GetCurrentProcessToken().IsElevated() {
		if err := elevate(what); err != nil {
			fail(errors.New("setting up the agent needs an administrator"), *pause)
		}
		return
	}
	var err error
	switch what {
	case "install":
		if err = install(*config, *later); err == nil {
			fmt.Println("The Orchestration Agent is set up. This PC now appears in the web interface of the orchestration server.")
		}
	case "uninstall":
		if err = uninstall(); err == nil {
			fmt.Println("The Orchestration Agent was removed.")
		}
	case screenArg: // started by the service, see screen_windows.go
		err = showScreen()
	case filesArg: // the same, see transfer_windows.go
		err = serveFiles()
	case resolutionArg: // the same, see resolution_windows.go
		err = setResolution(fs.Arg(0))
	case trayArg: // the same, see tray_windows.go
		err = showTray()
	case "version":
		fmt.Println(Version)
	default:
		fs.Usage()
		os.Exit(2)
	}
	fail(err, *pause)
}

func fail(err error, pause bool) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed:", err)
	}
	if pause {
		fmt.Print("\nPress Enter to close this window. ")
		bufio.NewReader(os.Stdin).ReadString('\n')
	}
	if err != nil {
		os.Exit(1)
	}
}

func elevate(what string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	p := windows.StringToUTF16Ptr
	return windows.ShellExecute(0, p("runas"), p(exe), p(what+" -pause"), nil, windows.SW_NORMAL)
}

// privateDir makes a folder that only administrators and the system can
// read, because it holds this PC's key.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, acl, nil)
}

func install(config string, later bool) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	file, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	program, c, err := splitConfig(file)
	if err != nil {
		return err
	}
	if config != "" {
		if c, err = readConfig(config); err != nil {
			return err
		}
	}
	if c == nil {
		return errors.New("this file does not know its server. Download the agent from the server's web interface, under Windows")
	}
	if err := checkConfig(c); err != nil {
		return err
	}
	if err := privateDir(dataDir()); err != nil {
		return err
	}
	// Setting it up again for the same server keeps this PC's own key.
	if old, err := readConfig(configPath(dataDir())); err == nil && old.Fingerprint == c.Fingerprint && c.Token == "" {
		c.Token = old.Token
	}

	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err == nil {
		stopService(s)
	}
	if err := os.MkdirAll(programDir(), 0o755); err != nil {
		return err
	}
	if !strings.EqualFold(self, programPath()) {
		if err := replaceFile(programPath(), program); err != nil {
			return err
		}
	}
	if err := writeJSON(configPath(dataDir()), c); err != nil {
		return err
	}
	if s == nil {
		s, err = m.CreateService(serviceName, programPath(), mgr.Config{StartType: mgr.StartAutomatic, DisplayName: displayName,
			Description: "Lets the orchestration server restart this PC, install software and updates, and run commands."})
		if err != nil {
			return err
		}
	}
	defer s.Close()
	again := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 3 * time.Second}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{again, again, {Type: mgr.ServiceRestart, Delay: time.Minute}}, 86400); err != nil {
		return err
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return err
	}
	if err := listInApps(); err != nil {
		return err
	}
	if later {
		return nil
	}
	return s.Start()
}

func replaceFile(path string, b []byte) error {
	if err := os.WriteFile(path+".new", b, 0o755); err != nil {
		return err
	}
	var err error
	for range 20 { // the old program needs a moment to end
		if err = os.Rename(path+".new", path); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

func stopService(s *mgr.Service) {
	s.Control(svc.Stop)
	for range 60 {
		if st, err := s.Query(); err != nil || st.State == svc.Stopped {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// listInApps shows the agent under Apps in the Windows settings.
func listInApps() error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, uninstallKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	for n, v := range map[string]string{"DisplayName": displayName, "DisplayVersion": Version, "Publisher": "Orchestration Server",
		"DisplayIcon": programPath(), "UninstallString": `"` + programPath() + `" uninstall`} {
		if err := k.SetStringValue(n, v); err != nil {
			return err
		}
	}
	for _, n := range []string{"NoModify", "NoRepair"} {
		if err := k.SetDWordValue(n, 1); err != nil {
			return err
		}
	}
	return nil
}

func uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if s, err := m.OpenService(serviceName); err == nil {
		stopService(s)
		err = s.Delete()
		s.Close()
		if err != nil {
			return err
		}
	}
	registry.DeleteKey(registry.LOCAL_MACHINE, uninstallKey)
	if err := os.RemoveAll(dataDir()); err != nil {
		return err
	}
	if self, _ := os.Executable(); strings.EqualFold(self, programPath()) {
		// A program can't delete itself, so this waits until it has ended.
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CmdLine: `cmd.exe /c ping -n 4 127.0.0.1 >nul & rmdir /s /q "` + programDir() + `"`}
		cmd.Dir = os.Getenv("SystemRoot")
		return cmd.Start()
	}
	return os.RemoveAll(programDir())
}

type service struct{}

func (service) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	dir, exe := dataDir(), programPath()
	openLog(filepath.Join(dir, "agent.log"))
	log.Printf("agent %s starts", Version)
	os.Remove(exe + ".old") // left from an update of the agent
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pc := &windowsPC{dir: dir}
	a, err := newAgent(dir, exe, pc)
	if err != nil {
		log.Print(err)
		return true, 1
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	go a.trays(ctx)
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case err := <-done:
			log.Print("agent ends: ", err)
			return true, 2 // Windows starts it again
		case r := <-req:
			switch r.Cmd {
			case svc.Interrogate:
				st <- r.CurrentStatus
			case svc.Stop, svc.Shutdown:
				st <- svc.Status{State: svc.StopPending}
				cancel()
				pc.shot.mu.Lock()
				pc.shot.stop()
				pc.shot.mu.Unlock()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
				return false, 0
			}
		}
	}
}

func openLog(path string) {
	if i, err := os.Stat(path); err == nil && i.Size() > 1<<20 {
		os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.SetOutput(io.Discard)
		return
	}
	log.SetOutput(f)
	log.SetFlags(log.LstdFlags)
}
