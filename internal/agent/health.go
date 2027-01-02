package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The firmware and hardware check. The server uses it for its own machine too.

// CheckHealth reads the state of this machine. It changes nothing.
func CheckHealth(ctx context.Context, quick bool) *proto.Health {
	dmi := func(n string) string { return readFile("/sys/class/dmi/id/" + n) }
	h := &proto.Health{Time: time.Now(), BIOS: strings.TrimSpace(dmi("bios_vendor") + " " + dmi("bios_version")), BIOSDate: dmi("bios_date"),
		Board: strings.TrimSpace(dmi("board_vendor") + " " + dmi("board_name")), Firmware: "bios",
		Security: []proto.SecurityFact{}, Devices: []proto.FirmwarePart{}, HWIDs: []string{}, CPU: []string{}, Drives: []proto.DriveHealth{}, Hot: []string{}}
	if _, err := os.Stat("/sys/firmware/efi"); err == nil {
		h.Firmware = "uefi"
	}
	for _, d := range disks() {
		if x, ok := driveHealth(ctx, d); ok {
			h.Drives = append(h.Drives, x)
		}
	}
	for _, mc := range glob("/sys/devices/system/edac/mc/mc[0-9]*") {
		h.ECC = true
		h.Corrected += counter(mc + "/ce_count")
		h.Uncorrected += counter(mc + "/ue_count")
	}
	h.Hot = append(h.Hot, hotSensors("/sys/class/hwmon")...)
	if quick {
		return h
	}
	h.CPU, h.CPUSafe = cpuFlaws("/sys/devices/system/cpu/vulnerabilities")
	if err := readFwupd(ctx, h); err != nil {
		h.Problem = err.Error()
	}
	return h
}

func glob(p string) []string { l, _ := filepath.Glob(p); return l }

func driveHealth(ctx context.Context, d proto.Disk) (proto.DriveHealth, bool) {
	name := d.Name
	if d.Model != "" {
		name += " (" + d.Model + ")"
	}
	x := proto.DriveHealth{Path: d.Path, Name: name}
	s, err := smartctl(ctx, "-H", "-A", "-c", "-n", "standby", "/dev/"+d.Name) // a drive that sleeps isn't woken
	if err != nil {
		return x, false
	}
	j := s.judge()
	x.Known, x.Failed, x.Note, x.Temp = j.known, j.failed, j.note, s.Temperature.Current
	return x, x.Known
}

// cpuFlaws lists the flaws that neither the processor nor the kernel takes care of.
func cpuFlaws(dir string) (open []string, safe int) {
	open = []string{}
	l, _ := os.ReadDir(dir)
	for _, f := range l {
		s := readFile(filepath.Join(dir, f.Name()))
		if strings.HasPrefix(s, "Vulnerable") {
			open = append(open, strings.ReplaceAll(f.Name(), "_", " ")+": "+s)
		} else if s != "" {
			safe++
		}
	}
	return
}

// hotSensors compares each temperature with the limit that its sensor has.
func hotSensors(dir string) (out []string) {
	for _, in := range glob(dir + "/hwmon*/temp*_input") {
		base := strings.TrimSuffix(in, "_input")
		num := func(n string) float64 { v, _ := strconv.ParseFloat(readFile(base+n), 64); return v / 1000 }
		t, limit := num("_input"), num("_crit")
		if m := num("_max"); limit <= 0 {
			limit = m
		}
		if limit < 40 || limit > 150 || t < limit || t > 200 {
			continue // some sensors report nonsense
		}
		name := readFile(filepath.Join(filepath.Dir(in), "name"))
		if l := readFile(base + "_label"); l != "" {
			name += " " + l
		}
		out = append(out, fmt.Sprintf("%s: %.0f °C, its limit is %.0f °C", name, t, limit))
	}
	return
}

// ---- fwupd ----

type fwupdJSON struct {
	SecurityAttributes []struct {
		AppstreamID      string `json:"AppstreamId"`
		Name             string
		HsiResult        string
		HsiResultSuccess string
		URI              string `json:"Uri"`
		Flags            []string
	}
	Devices []struct {
		Name          string
		DeviceID      string   `json:"DeviceId"`
		GUID          []string `json:"Guid"`
		Vendor        string
		Version       string
		VersionRaw    uint64
		VersionFormat string
		Flags         []string
	}
}

// fwupdtool answers in JSON, sometimes after other lines.
func fwupdtool(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := trace.Command(ctx, "fwupdtool", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "HOME=/root")
	return cmd.Output()
}

func parseFwupd(b []byte, h *proto.Health) error {
	i := slices.Index(b, '{')
	if i < 0 {
		return errors.New("fwupd gave no answer")
	}
	var x fwupdJSON
	if err := json.Unmarshal(b[i:], &x); err != nil {
		return errors.New("fwupd gave an unknown answer")
	}
	for _, a := range x.SecurityAttributes {
		h.Security = append(h.Security, proto.SecurityFact{ID: strings.TrimPrefix(a.AppstreamID, "org.fwupd.hsi."), Name: a.Name, Result: a.HsiResult, Want: a.HsiResultSuccess, Flags: a.Flags, URL: a.URI})
	}
	for _, d := range x.Devices {
		if d.Version != "" && len(d.GUID) > 0 {
			h.Devices = append(h.Devices, proto.FirmwarePart{ID: d.DeviceID, Name: d.Name, Vendor: d.Vendor, GUIDs: d.GUID, Version: d.Version, Raw: d.VersionRaw, Format: d.VersionFormat, Updatable: slices.Contains(d.Flags, "updatable")})
		}
	}
	return nil
}

var hwidRE = regexp.MustCompile(`(?m)^\s*\{?([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\}?\s+<-`)

func readFwupd(ctx context.Context, h *proto.Health) error {
	b, err := fwupdtool(ctx, "security", "--json", "--force")
	if err != nil && len(b) == 0 {
		return errors.New("fwupd could not read the firmware")
	}
	if err := parseFwupd(b, h); err != nil {
		return err
	}
	if b, _ = fwupdtool(ctx, "get-devices", "--json"); len(b) > 0 {
		if err := parseFwupd(b, h); err != nil {
			return err
		}
	}
	b, _ = fwupdtool(ctx, "hwids")
	for _, m := range hwidRE.FindAllSubmatch(b, -1) {
		h.HWIDs = append(h.HWIDs, string(m[1]))
	}
	return nil
}

// ---- updates ----

var fwPercentRE = regexp.MustCompile(`^(.*?)[:…?. ]+\s*(\d{1,3})%$`)

// InstallFirmware writes a firmware file to a device. fwupd checks that the file
// is signed and fits. progress gets what it does, and how far it is.
func InstallFirmware(ctx context.Context, file, device string, progress func(step string, percent float64)) error {
	var out tail
	why := ""
	err := tool(ctx, "/", func(l string) {
		l, redo := strings.CutSuffix(l, "\r")
		l = strings.TrimSpace(ansiRE.ReplaceAllString(l, ""))
		if m := fwPercentRE.FindStringSubmatch(l); m != nil {
			p, _ := strconv.ParseFloat(m[2], 64)
			progress(m[1], p)
			return
		}
		if l != "" {
			out.add(l, redo)
			why = l
		}
	}, "fwupdtool", "install", file, device, "--assume-yes", "--no-reboot-check", "--no-device-prompt")
	if errors.Is(err, errCanceled) {
		return err
	}
	if err != nil {
		if why == "" {
			why = err.Error()
		}
		return fmt.Errorf("fwupd refused or could not install it: %s", why)
	}
	return nil
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

func (a *Agent) installFirmware(ctx context.Context, j *job, in *proto.InstallFirmware) error {
	a.step(j, "Loading the firmware from the server")
	if b, err := hex.DecodeString(in.SHA256); err != nil || len(b) != sha256.Size {
		return errors.New("bad checksum")
	}
	r, err := a.get(ctx, "/agent/firmware/"+in.SHA256)
	if err != nil {
		return fmt.Errorf("the firmware could not be loaded from the server: %w", err)
	}
	defer r.Body.Close()
	f, err := os.CreateTemp("", "firmware-*.cab")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, sum), r.Body)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != in.SHA256 {
		return errors.New("the firmware file arrived damaged")
	}
	// Stopping halfway could leave the device without firmware.
	return InstallFirmware(context.WithoutCancel(ctx), f.Name(), in.Device, func(step string, p float64) {
		j.update(func(s *proto.JobStatus) { s.Step, s.Percent = step, p })
		a.jobs.changed()
	})
}

// get loads something from the server with the client's key.
func (a *Agent) get(ctx context.Context, p string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+a.boot.Server+p, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.boot.Token)
	r, err := a.http.Do(req)
	if err != nil {
		return nil, errors.New("the server does not answer")
	}
	if r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 300))
		r.Body.Close()
		return nil, errors.New(strings.TrimSpace(string(b)))
	}
	return r, nil
}
