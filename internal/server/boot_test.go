package server

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const espID = "0a1b2c3d-0000-1111-2222-0123456789ab"

// bootServer has one client with a GPT drive, one with the older table, and a USB drive.
func bootServer(t *testing.T) *Server {
	s, _ := testServer(t)
	h := hello(uuidA, proto.ModeHypervisor, macA)
	h.Inventory.Firmware = "uefi"
	h.Inventory.Disks = []proto.Disk{
		{Name: "sda", Path: "/dev/sda", Model: "Big ${x} || disk", SizeBytes: 1 << 40, Table: "gpt", TableID: "11111111-2222-3333-4444-555555555555", BIOSBoot: true,
			Partitions: []proto.Partition{{Name: "sda1", ID: espID, Type: espGUID, FSType: "vfat"}, {Name: "sda2", FSType: "ext4", ID: "x"}}},
		{Name: "sdb", Path: "/dev/sdb", SizeBytes: 1 << 40, Table: "dos", TableID: "1a2b3c4d", BIOSBoot: true},
		{Name: "sdc", Path: "/dev/sdc", BootDrive: true, Transport: "usb"},
		{Name: "sdd", Path: "/dev/sdd", Transport: "usb", Model: "Stick", Table: "dos", TableID: "0000000a",
			Partitions: []proto.Partition{{Name: "sdd1", ID: "0000000a-01", Type: "0xc", FSType: "vfat"}}},
	}
	h.Inventory.BootEntries = []proto.BootEntry{{Number: "0003", Name: "ubuntu", Partition: espID, File: `\EFI\ubuntu\shimx64.efi`},
		{Number: "0004", Name: "bad", Partition: espID, File: "\\x\nshell"}}
	if err := s.store.Update(func(st *State) error { reg(t, st, h, ""); return nil }); err != nil {
		t.Fatal(err)
	}
	return s
}

func choose(t *testing.T, s *Server, choice string, once bool) int {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"choice": choice, "once": once})
	return do(t, s.localOnly(s.api()), "POST", "/api/clients/100/boot", string(b)).Code
}

func TestBootChoices(t *testing.T) {
	s := bootServer(t)
	entry := "efi:" + espID + `:\EFI\ubuntu\shimx64.efi`
	for _, bad := range []string{"windows", "drive:/dev/sdc", "drive:/dev/sdz", "efi:" + espID + `:\EFI\x.efi`, "efi:" + espID + ":\\x\nshell", OrchStorage} {
		if choose(t, s, bad, false) != 400 || choose(t, s, bad, true) != 400 {
			t.Errorf("%q was accepted", bad)
		}
	}
	for choice, want := range map[string]string{
		"drive:/dev/sda": "--uuid " + espID, "drive:/dev/sdb": "sanboot --no-describe --uuid 1a2b3c4d-0000-0000-0000-000000000000",
		"usb": "--uuid 0000000a-0001-0000-0000-000000000000", entry: hex.EncodeToString([]byte(`\EFI\ubuntu\shimx64.efi`)),
	} {
		if c := choose(t, s, choice, false); c != 200 {
			t.Fatalf("%q: %d", choice, c)
		}
		b := bootFile(s)
		if !strings.Contains(b, want) || !strings.Contains(b, "orch.fallback=1") || strings.Contains(b, "${x}") || strings.Contains(b, "%!") {
			t.Errorf("%s: boot file lacks %q\n%s", choice, want, b)
		}
		if strings.Count(b, "#!ipxe") != 1 || !strings.HasPrefix(b, "#!ipxe\n") {
			t.Errorf("%s: %s", choice, b)
		}
	}
	// The firmware's own entry comes before the usual places.
	choose(t, s, "drive:/dev/sda", false)
	b := bootFile(s)
	if strings.Index(b, "/EFI/ubuntu/") > strings.Index(b, "/EFI/Microsoft/") {
		t.Error(b)
	}
	if !strings.Contains(b, "ipxe/ipxe.lkrn") || strings.Contains(b, "ipxe/ipxe.efi") {
		t.Error("only BIOS machines need the newer iPXE for a GPT drive")
	}
}

func TestNextStartOnly(t *testing.T) {
	s := bootServer(t)
	h := s.plainHandler()
	if choose(t, s, "drive:/dev/sda", true) != 200 {
		t.Fatal("not accepted")
	}
	c := s.store.Get().client(100)
	url := "/start/" + c.Token + "/" + c.Next.ID
	b := bootFile(s)
	if !strings.Contains(b, "http://10.77.0.1"+url) || !strings.Contains(b[strings.Index(b, "/start/"):], "orch.mode=hypervisor") {
		t.Fatal(b)
	}
	if w := do(t, h, "GET", "/start/"+strings.Repeat("0", 32)+"/"+c.Next.ID, ""); w.Code != 404 {
		t.Error("wrong key accepted")
	}
	if w := do(t, h, "GET", url, ""); w.Code != 200 || !strings.Contains(w.Body.String(), espID) {
		t.Error(w.Code, w.Body)
	}
	if w := do(t, h, "GET", url, ""); w.Code == 200 {
		t.Error("a choice for one start was used twice")
	}
	c = s.store.Get().client(100)
	if c.Next != nil || c.LastStart == nil || !c.LastStart.Once || strings.Contains(bootFile(s), "/start/") {
		t.Errorf("%+v", c)
	}
	// Once into the hypervisor, from a client that normally runs its own system.
	choose(t, s, "drive:/dev/sda", false)
	if err := s.bootOnce(t.Context(), 100, OrchHypervisor); err != nil {
		t.Fatal(err)
	}
	c = s.store.Get().client(100)
	if w := do(t, h, "GET", "/start/"+c.Token+"/"+c.Next.ID, ""); !strings.Contains(w.Body.String(), "orch.once=1") {
		t.Error(w.Body)
	}
	if w := do(t, h, "GET", "/start/"+c.Token+"/every", ""); w.Code != 200 || !strings.Contains(w.Body.String(), espID) {
		t.Error(w.Body)
	}
	s.startFailed(100)
	if !s.store.Get().client(100).LastStart.Failed {
		t.Error("the failure is not remembered")
	}
}

func TestOldWindowsChoice(t *testing.T) {
	esp := "0a1b2c3d-0000-1111-2222-0123456789aa"
	st, err := decodeState([]byte(`{"version":1,"clients":[{"id":100,"token":"` + strings.Repeat("a", 32) + `","orchestration":"windows","uuid":"` + uuidA + `",
	 "deploy":{"disk":"/dev/disk/by-id/ata-X","edition":"Windows 11 Pro","stage":"ready","esp":"` + esp + `","biosDrive":"0x80"},
	 "inventory":{"firmware":"uefi","disks":[{"name":"sda","path":"/dev/disk/by-id/ata-X"}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := st.client(100)
	b := c.bootScript("10.77.0.1", "ff")
	if !c.startsLocally() || !strings.Contains(b, "--uuid "+esp) || strings.Index(b, "--drive 0x80") > strings.Index(b, "--drive 0x81") {
		t.Error(b)
	}
	if n := c.choiceName(c.Orchestration); !strings.Contains(n, "Windows 11 Pro") {
		t.Error(n)
	}
}

func TestNetboot(t *testing.T) {
	s := bootServer(t)
	b, err := keaConfig(s.store.Get(), "eth0")
	if err != nil {
		t.Fatal(err)
	}
	vm := strings.ReplaceAll(s.store.Get().client(100).first().Config.NICs[0].MAC, ":", "")
	for _, w := range []string{"undionly.kpxe", "snponly.efi", "pkt4.mac == 0x" + vm} {
		if !strings.Contains(string(b), w) {
			t.Errorf("DHCP configuration lacks %s", w)
		}
	}
}

func TestSAN(t *testing.T) {
	s := bootServer(t)
	api := s.localOnly(s.api())
	put := func(body string) int { return do(t, api, "PUT", "/api/clients/100/san", body).Code }
	for _, bad := range []string{`{"drives":[]}`, `{"drives":["/dev/sdc"]}`, `{"drives":["/dev/sdz"]}`, `{"drives":["/dev/sda","/dev/sda"]}`} {
		if put(bad) != 400 {
			t.Errorf("%s was accepted", bad)
		}
	}
	if put(`{"drives":["/dev/sda","/dev/sdb"],"auth":true}`) != 200 || choose(t, s, OrchStorage, false) != 200 {
		t.Fatal("not accepted")
	}
	c := s.store.Get().client(100)
	n := c.sanConfig()
	if len(n.Targets) != 2 || n.Targets[0].IQN != "iqn.2026-12.lan.orch:client-100:sda" || len(n.Password) != 16 || n.User == "" {
		t.Errorf("%+v", n)
	}
	if !strings.Contains(bootFile(s), "orch.mode=storage") {
		t.Error(bootFile(s))
	}
	put(`{"drives":["/dev/sda"]}`)
	if x := s.store.Get().client(100); x.SAN.Password != n.Password || x.sanConfig().User != "" {
		t.Error("the password changed, or it is still needed")
	}
}

func TestMagicPacket(t *testing.T) {
	b := proto.MagicPacket(macA)
	if len(b) != 102 || b[5] != 0xff || b[6] != 0xaa || b[101] != 0x01 || proto.MagicPacket("x") != nil {
		t.Errorf("%x", b)
	}
}
