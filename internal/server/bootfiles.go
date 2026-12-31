package server

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$`)

// Boards whose maker never set a UUID ship one of these, so many machines
// share it and it can't name a boot file.
var placeholderUUIDs = map[string]bool{
	"00000000-0000-0000-0000-000000000000": true,
	"ffffffff-ffff-ffff-ffff-ffffffffffff": true,
	"03000200-0400-0500-0006-000700080009": true,
	"00020003-0004-0005-0006-000700080009": true,
	"12345678-1234-5678-90ab-cddeefaabbcc": true,
}

func usableUUID(u string) bool { return uuidRE.MatchString(u) && !placeholderUUIDs[u] }

// entryScript is what every client's iPXE drive loads first. It tries the
// client's own boot file by UUID, then by MAC address for older machines. A
// machine that has neither is new and starts the default orchestration.
const entryScript = `#!ipxe
# Written by the orchestration server. Do not edit: it is regenerated.
echo Orchestration server ${next-server} found.
isset ${uuid} && chain --autofree tftp://${next-server}/clients/uuid-${uuid}.ipxe ||
chain --autofree tftp://${next-server}/clients/mac-${netX/mac:hexhyp}.ipxe ||
chain --autofree tftp://${next-server}/new-client.ipxe
`

func linuxScript(comment, ip, fingerprint, mode, token string) string {
	args := []string{
		"initrd=initrd.img", "boot=live",
		"fetch=http://" + ip + "/boot/filesystem.squashfs",
		"BOOTIF=01-${netX/mac:hexhyp}", "ethdevice-timeout=60",
		// Never touch the client's own drives: they belong to the VM.
		"noswap", "nopersistence", "systemd.gpt_auto=0",
		"panic=20", "quiet",
		"vga=792", // on BIOS machines a picture of 1024x768 instead of text, to show the VM on. UEFI has one already.
		"orch.mode=" + mode, "orch.server=" + ip, "orch.fp=" + fingerprint,
		"orch.uuid=${uuid}", "orch.mac=${netX/mac}",
	}
	if token != "" {
		args = append(args, "orch.token="+token)
	}
	if mode == proto.ModeHypervisor {
		args = append(args, "intel_iommu=on", "iommu=pt")
	}
	return fmt.Sprintf(`#!ipxe
# Written by the orchestration server. Do not edit: it is regenerated.
# %s
imgfree
kernel http://%s/boot/vmlinuz %s
initrd --name initrd.img http://%s/boot/initrd.img
boot
`, comment, ip, strings.Join(args, " "), ip)
}

// localScript starts the client from its own drive.
func localScript(comment string, d *Deploy) string {
	esp, first := "", "0x81"
	if d != nil && d.ESP != "" {
		esp = " --uuid " + d.ESP
	}
	if d != nil && d.BIOSDrive != "" {
		first = d.BIOSDrive
	}
	other := "0x80" // the iPXE drive itself, unless the BIOS started it as a CD
	if first == other {
		other = "0x81"
	}
	return fmt.Sprintf(`#!ipxe
# Written by the orchestration server. Do not edit: it is regenerated.
# %s
imgfree
echo Starting from this computer's own drive...
iseq ${platform} efi && goto efi ||
sanboot --no-describe --drive %s ||
sanboot --no-describe --drive %s ||
goto failed
:efi
sanboot --no-describe --drive 0%s --filename \EFI\Microsoft\Boot\bootmgfw.efi ||
:failed
echo Windows could not be started from this computer's own drive.
echo To start the QEMU hypervisor instead, choose it for this client on the orchestration server.
sleep 20
reboot
`, comment, first, other, esp)
}

func bootMode(orchestration string) string {
	switch orchestration {
	case OrchHypervisor:
		return proto.ModeHypervisor
	case OrchWindows:
		return bootLocal
	}
	return proto.ModeInventory
}

// bootLocal stands for the client's own drive, where no agent of ours runs.
const bootLocal = "local"

// clientMode is what a client should run now. Installing Windows needs the hypervisor.
func clientMode(c *Client) string {
	if c.Deploy.active() {
		return proto.ModeHypervisor
	}
	return bootMode(c.Orchestration)
}

func bootFileNames(c *Client) []string {
	if !c.ByMAC && usableUUID(c.UUID) {
		return []string{"uuid-" + c.UUID + ".ipxe"}
	}
	var out []string
	for _, m := range c.MACs {
		if macRE.MatchString(m) {
			out = append(out, "mac-"+strings.ReplaceAll(m, ":", "-")+".ipxe")
		}
	}
	return out
}

// bootFiles returns every file of the TFTP directory, by relative path.
func bootFiles(s *State, fingerprint string) map[string]string {
	ip := s.Settings.IP()
	out := map[string]string{
		"boot.ipxe":       entryScript,
		"new-client.ipxe": linuxScript("New client: "+orchNames[OrchDefault], ip, fingerprint, bootMode(OrchDefault), ""),
	}
	for _, c := range s.Clients {
		mode, what := clientMode(c), fmt.Sprintf("Client %d: %s", c.ID, orchNames[c.Orchestration])
		body := linuxScript(what, ip, fingerprint, mode, c.Token)
		if mode == bootLocal {
			body = localScript(what, c.Deploy)
		}
		for _, n := range bootFileNames(c) {
			out["clients/"+n] = body
		}
	}
	return out
}

// syncBootFiles makes dir hold exactly the given files.
func syncBootFiles(dir string, files map[string]string) error {
	cdir := filepath.Join(dir, "clients")
	if err := os.MkdirAll(cdir, 0o755); err != nil {
		return err
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if old, err := os.ReadFile(p); err == nil && string(old) == body {
			continue
		}
		if err := writeAtomic(p, []byte(body), 0o644); err != nil {
			return err
		}
	}
	ents, err := os.ReadDir(cdir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if _, ok := files["clients/"+e.Name()]; !ok {
			if err := os.Remove(filepath.Join(cdir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
