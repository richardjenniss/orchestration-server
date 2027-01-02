package server

import (
	"strings"
	"testing"
)

const lsblk = `{"blockdevices":[
 {"name":"sda","type":"disk","size":8000000000,"model":"Boot","tran":"usb","fstype":"iso9660","label":"ORCH-SYS","mountpoints":["/run/live/medium"],"children":[{"name":"sda1","type":"part","size":1,"partn":1,"mountpoints":[null]}]},
 {"name":"sdb","type":"disk","size":1000204886016,"model":"Disk ","serial":"S1","tran":"sata","pttype":"gpt","mountpoints":[null],"children":[
  {"name":"sdb1","type":"part","size":104857600,"fstype":"vfat","uuid":"AAAA-0001","partn":1,"start":2048,"mountpoints":["/srv/storage/s00000001"]},
  {"name":"sdb2","type":"part","size":1073741824,"fstype":"ntfs","label":"DATA","uuid":"4498EF231050A4CC","partn":2,"start":4196352,"mountpoints":[null]}]},
 {"name":"sdc","type":"disk","size":4000000000,"model":"Empty","serial":"S2","mountpoints":["/share/films"]},
 {"name":"sdd","type":"disk","size":4000000000,"model":"Raid","mountpoints":[null],"children":[{"name":"md0","type":"raid1","size":4000000000,"mountpoints":[null]}]},
 {"name":"sde","type":"disk","size":4000000000,"model":"Old","pttype":"dos","mountpoints":[null],"children":[{"name":"sde1","type":"part","size":1048576000,"fstype":"ext4","uuid":"1111-2222","partn":1,"start":2048,"mountpoints":["/home"]}]},
 {"name":"sdf","type":"disk","size":0,"model":"Card reader","mountpoints":[null]},
 {"name":"zram0","type":"disk","size":4000000000,"mountpoints":["[SWAP]"]}]}`

func TestDrives(t *testing.T) {
	st := newState()
	st.Storages = []*Storage{{ID: "s00000001", Name: "isos", Kind: "usb", FSUUID: "AAAA-0001"}}
	l, err := parseDrives([]byte(lsblk), "/srv/storage", st.Storages)
	if err != nil || len(l) != 5 {
		t.Fatalf("%+v %v", l, err)
	}
	for i, blocked := range []bool{true, false, false, true, true} {
		if (l[i].Blocked != "") != blocked {
			t.Errorf("%s: %q", l[i].Device, l[i].Blocked)
		}
	}
	d := l[1]
	if len(d.Parts) != 2 || d.Parts[0].StorageID != "s00000001" || !d.Parts[1].Usable {
		t.Errorf("%+v", d.Parts)
	}
	if len(d.Free) != 2 || d.Free[0].Start != 2048+204800 || d.Free[0].Start*sector+d.Free[0].Size != 4196352*sector || d.Free[1].Start != 4196352+2097152 {
		t.Errorf("%+v", d.Free)
	}
	req := func(f func(*formatRequest)) *formatRequest {
		r := &formatRequest{What: formatDrive, Device: "sdc", Model: "Empty", Serial: "S2", Size: 4000000000, FSType: "ntfs", Name: "x"}
		f(r)
		return r
	}
	sdb := func(r *formatRequest) { r.Device, r.Model, r.Serial, r.Size = "sdb", "Disk", "S1", 1000204886016 }
	part, script, err := planFormat(req(func(*formatRequest) {}), l, st)
	if err != nil || part != nil || !strings.HasPrefix(script, "start=2048, size=7806976,") || !strings.Contains(script, "EBD0A0A2") {
		t.Errorf("%v %q %v", part, script, err)
	}
	if part, _, err := planFormat(req(func(r *formatRequest) { sdb(r); r.What, r.Partition, r.FSUUID = formatPart, "sdb2", "4498EF231050A4CC" }), l, st); err != nil || part.Number != 2 {
		t.Errorf("%v %v", part, err)
	}
	if _, script, err := planFormat(req(func(r *formatRequest) { sdb(r); r.What, r.Start, r.Bytes = formatFree, d.Free[0].Start, 1<<30 }), l, st); err != nil || script != "start=206848, size=2097152, type=EBD0A0A2-B9E5-4433-87C0-68B6B72699C7\n" {
		t.Errorf("%q %v", script, err)
	}
	for n, f := range map[string]func(*formatRequest){
		"boot drive":        func(r *formatRequest) { r.Device, r.Model, r.Serial, r.Size = "sda", "Boot", "", 8000000000 },
		"mounted drive":     func(r *formatRequest) { r.Device, r.Model, r.Serial, r.Size = "sde", "Old", "", 4000000000 },
		"another drive":     func(r *formatRequest) { r.Serial = "S3" },
		"drive in use":      sdb,
		"partition in use":  func(r *formatRequest) { sdb(r); r.What, r.Partition, r.FSUUID = formatPart, "sdb1", "AAAA-0001" },
		"changed partition": func(r *formatRequest) { sdb(r); r.What, r.Partition, r.FSUUID = formatPart, "sdb2", "old" },
		"too large":         func(r *formatRequest) { r.Bytes = 5000000000 },
		"unknown format":    func(r *formatRequest) { r.FSType = "ext4 /dev/sda" },
		"not free":          func(r *formatRequest) { sdb(r); r.What, r.Start = formatFree, 4196352 },
	} {
		if _, _, err := planFormat(req(f), l, st); err == nil {
			t.Errorf("%s was accepted", n)
		}
	}
}

func TestLabel(t *testing.T) {
	for _, c := range [][3]string{{"Büro: ISO-Files 2027", "vfat", "BRO ISO-FIL"}, {"orch-data", "ext4", "ORCH data"}, {"漢字", "ntfs", "STORAGE"}, {"-L x", "ntfs", "-L x"}} {
		if l := fsLabel(c[0], c[1]); l != c[2] {
			t.Errorf("%q: %q", c[0], l)
		}
	}
}

func TestSecondaryDNS(t *testing.T) {
	s := newState()
	s.Settings.DNS2 = "1.1.1.1"
	if err := s.Settings.validate(); err != nil {
		t.Fatal(err)
	}
	if b, _ := keaConfig(s, "eth0"); !strings.Contains(string(b), `"10.77.0.1, 1.1.1.1"`) {
		t.Error(string(b))
	}
	for _, d := range []string{"10.77.0.1", "dns.example", "1.1.1.1, 2.2.2.2"} {
		s.Settings.DNS2 = d
		if s.Settings.validate() == nil {
			t.Errorf("%q was accepted", d)
		}
	}
}
