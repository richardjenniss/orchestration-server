package agent

import (
	"os"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestParseCmdline(t *testing.T) {
	b := ParseCmdline("boot=live orch.mode=hypervisor orch.server=10.77.0.1 orch.fp=ab orch.uuid=4C4C orch.mac=AA:bb orch.token=t quiet\n")
	if b != (Boot{Mode: "hypervisor", Server: "10.77.0.1", Fingerprint: "ab", UUID: "4c4c", MAC: "aa:bb", Token: "t"}) {
		t.Errorf("%+v", b)
	}
}

func TestParseDisks(t *testing.T) {
	d := listDisks(parseBlock([]byte(`{"blockdevices":[
	 {"name":"sda","type":"disk","size":500,"model":"WD  ","rota":true,"tran":"sata","children":[{"name":"sda1","type":"part","size":400,"fstype":"ntfs","label":"Windows"}]},
	 {"name":"sdb","type":"disk","size":60,"tran":"usb","children":[{"name":"sdb1","label":"ORCH-IPXE","fstype":"vfat"}]},
	 {"name":"zram0","type":"disk","size":60},{"name":"loop0","type":"loop","size":9},{"name":"sr0","type":"rom","size":9},
	 {"name":"sdc","type":"disk","size":70,"fstype":"exfat","label":"BIG"}]}`)),
		map[string]string{"sda": "/dev/disk/by-id/ata-WD", "sda1": "/dev/disk/by-id/ata-WD-part1"})
	if len(d) != 3 || d[0].Partitions[0].Path != "/dev/disk/by-id/ata-WD-part1" || len(d[2].Partitions) != 1 || d[2].Partitions[0].Path != "/dev/sdc" {
		t.Fatalf("%+v", d)
	}
	if d[0].Path != "/dev/disk/by-id/ata-WD" || d[0].BootDrive || d[0].Model != "WD" || !d[1].BootDrive || d[1].Path != "/dev/sdb" {
		t.Errorf("%+v", d)
	}
}

func TestParseCPU(t *testing.T) {
	one := "processor\t: %\nmodel name\t: Xeon\nphysical id\t: 0\ncore id\t: 0\n\n"
	m, s, c, th := parseCPU(one + one)
	if m != "Xeon" || s != 1 || c != 1 || th != 2 {
		t.Error(m, s, c, th)
	}
}

func TestProcTimes(t *testing.T) {
	cpu, start := procTimes("12 (a b) c) S 1 2 3 4 5 6 7 8 9 10 100 20 0 0 20 0 3 0 777 1 2")
	if cpu != 120 || start != 777 {
		t.Error(cpu, start)
	}
}

func TestQEMUArgs(t *testing.T) {
	c := &proto.VMConfig{UUID: "u", Cores: 2, MemoryMB: 1024, Firmware: "uefi", Boot: "iso",
		Disks: []proto.VMDisk{{Path: "/dev/disk/by-id/ata-a,b", Bus: "sata"}, {Path: "/dev/x", Bus: "virtio"}},
		NICs:  []proto.VMNIC{{Model: "e1000e", MAC: "52:54:00:00:00:01"}}}
	a := strings.Join(qemuArgs(c, &isoDrive{path: "/run/orch/iso/a, b.iso"}, "/run/orch", true), "\n")
	for _, w := range []string{`"filename":"/dev/disk/by-id/ata-a,b"`, `"filename":"/run/orch/iso/a, b.iso"`, "accel=kvm", "OVMF_CODE_4M.fd",
		`"bootindex":1,"bus":"ide.5"`, `"bootindex":10,"bus":"ide.0"`, "ifname=orchtap0"} {
		if !strings.Contains(a, w) {
			t.Errorf("missing %s in\n%s", w, a)
		}
	}
	c.Boot = "disk"
	a = strings.Join(qemuArgs(c, nil, "/run/orch", false), "\n")
	if !strings.Contains(a, `"bootindex":1,"bus":"ide.0"`) || !strings.Contains(a, "accel=tcg") || strings.Contains(a, "ide-cd") {
		t.Error(a)
	}
}

func TestNetSetup(t *testing.T) {
	d := t.TempDir()
	if err := NetSetup(Boot{MAC: "aa:bb:cc:dd:ee:ff"}, d); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(d + "/20-boot.network")
	if !strings.Contains(string(b), "MACAddress=aa:bb:cc:dd:ee:ff") || !strings.Contains(string(b), "Bridge=br0") {
		t.Errorf("%s", b)
	}
	if NetSetup(Boot{MAC: "x\n[Match]"}, d) == nil {
		t.Error("bad address accepted")
	}
}
