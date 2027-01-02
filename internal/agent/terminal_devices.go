package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// ---- sound, USB drives, printers ----

// soundConf makes the sound output and input of this client ALSA's default.
func soundConf(ctx context.Context) string {
	l := readFile("/proc/asound/pcm")
	part := func(dir string) string {
		x := pickSound(l, dir)
		if x == nil {
			return "\"null\""
		}
		run(ctx, "alsactl", "init", fmt.Sprint(x.card)) // Linux starts with every output muted
		return fmt.Sprintf("\"plughw:%d,%d\"", x.card, x.device)
	}
	return "pcm.!default {\n  type asym\n  playback.pcm " + part("playback") + "\n  capture.pcm " + part("capture") + "\n}\n"
}

var usbFS = map[string]string{"vfat": "vfat", "exfat": "exfat", "ntfs": "ntfs3"}

// shareUSB keeps the USB drives that are plugged in mounted below dir, for the
// user that runs FreeRDP, until stop is called.
func shareUSB(dir string, cred *syscall.Credential) (stop func()) {
	os.MkdirAll(dir, 0o755)
	mounted := map[string]string{} // folder by partition
	look := func() {
		parts := map[string]proto.Partition{}
		for _, d := range listDisks(blockDevices(), nil) {
			if d.Transport == "usb" && !d.BootDrive {
				for _, p := range d.Partitions {
					if usbFS[p.FSType] != "" {
						parts[p.Name] = p
					}
				}
			}
		}
		for n, to := range mounted {
			if _, ok := parts[n]; !ok {
				if to != "-" {
					closeStore(context.Background(), to)
				}
				delete(mounted, n)
			}
		}
		for n, p := range parts {
			if mounted[n] != "" {
				continue
			}
			to := filepath.Join(dir, folderName(p, n))
			if _, err := os.Stat(to); err == nil {
				to += " " + n
			}
			os.Mkdir(to, 0o755)
			opts := fmt.Sprintf("nosuid,nodev,noexec,noatime,uid=%d,gid=%d,umask=077", cred.Uid, cred.Gid)
			if p.FSType == "vfat" {
				opts += ",utf8,flush" // it may be pulled at any time
			}
			err := run(context.Background(), "mount", "-i", "-t", usbFS[p.FSType], "-o", opts, "--", "/dev/"+n, to)
			if err != nil { // such as NTFS that was not closed properly
				err = run(context.Background(), "mount", "-i", "-t", usbFS[p.FSType], "-o", "ro,"+opts, "--", "/dev/"+n, to)
			}
			if err != nil {
				log.Print("USB drive: ", err)
				os.Remove(to)
				to = "-" // not again until it is plugged in once more
			}
			mounted[n] = to
		}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	look()
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-time.After(2 * time.Second):
				look()
			}
		}
	}()
	return func() {
		close(quit)
		<-done
		for _, to := range mounted {
			if to != "-" {
				closeStore(context.Background(), to)
			}
		}
	}
}

func folderName(p proto.Partition, dev string) string {
	n := strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`\/:*?"<>|,`, r) {
			return '_'
		}
		return r
	}, strings.Trim(p.Label, ". "))
	if n == "" {
		return "USB drive " + dev
	}
	return n
}

// printBackend writes a job to a printer as it is. CUPS can do that itself, but
// only with its filters, which are not in the image. A printer can be busy with
// something else for a while.
const printBackend = `#!/bin/sh
[ $# -ge 5 ] || exit 0
to=${DEVICE_URI#orch:}
until [ -c "$to" ] && (: > "$to") 2>/dev/null; do sleep 2; done
exec cat "${6:--}" > "$to"
`

// startCUPS offers the printers that are plugged into this client to FreeRDP.
// They get the data as the driver on the remote computer made it.
func (r *terminalManager) startCUPS(ctx context.Context) (names []string, socket string, stop func()) {
	stop = func() {}
	trace.Command(ctx, "modprobe", "usblp").Run()
	l, _ := filepath.Glob("/dev/usb/lp*")
	if len(l) == 0 {
		return
	}
	dir := filepath.Join(r.dir, "cups")
	os.RemoveAll(dir)
	for _, d := range []string{"spool", "cache", "state"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.MkdirAll(filepath.Join(dir, "bin/backend"), 0o755)
	os.Symlink("/usr/lib/cups/daemon", filepath.Join(dir, "bin/daemon"))
	// Only root may run it, so CUPS runs it as root.
	if err := os.WriteFile(filepath.Join(dir, "bin/backend/orch"), []byte(printBackend), 0o700); err != nil {
		return nil, "", stop
	}
	socket = filepath.Join(dir, "sock")
	files := fmt.Sprintf("FileDevice Yes\nSystemGroup root\nServerRoot %[1]s\nServerBin %[1]s/bin\nRequestRoot %[1]s/spool\nCacheDir %[1]s/cache\nStateDir %[1]s/state\nErrorLog %[1]s/error.log\nAccessLog %[1]s/access.log\nPageLog %[1]s/page.log\n", dir)
	conf := "Listen " + socket + "\nBrowsing Off\nDefaultAuthType None\nMaxJobs 50\nPreserveJobHistory No\n<Location />\n  Order allow,deny\n  Allow all\n</Location>\n"
	list := ""
	for _, p := range l {
		n := "Printer-" + strings.TrimPrefix(filepath.Base(p), "lp")
		names = append(names, n)
		list += fmt.Sprintf("<Printer %s>\nInfo %s\nDeviceURI orch:%s\nState Idle\nAccepting Yes\nShared No\nErrorPolicy abort-job\n</Printer>\n", n, n, p)
	}
	for n, text := range map[string]string{"cups-files.conf": files, "cupsd.conf": conf, "printers.conf": list} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(text), 0o644); err != nil {
			return nil, "", stop
		}
	}
	cmd := trace.Plain(ctx, "/usr/sbin/cupsd", "-f", "-c", filepath.Join(dir, "cupsd.conf"), "-s", filepath.Join(dir, "cups-files.conf"))
	if err := cmd.Start(); err != nil {
		log.Print("printers: ", err)
		return nil, "", stop
	}
	stop = func() { cmd.Process.Signal(syscall.SIGTERM); cmd.Wait() }
	for range 40 {
		if _, err := os.Stat(socket); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Print("printers: cupsd did not start")
	return nil, socket, stop
}
