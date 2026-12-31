package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

func fakeWIM(xml string) []byte {
	u := utf16.Encode([]rune("\ufeff" + xml))
	b := make([]byte, 208)
	copy(b, "MSWIM\x00\x00\x00")
	binary.LittleEndian.PutUint64(b[72:], uint64(2*len(u))|2<<56) // the top byte holds flags
	binary.LittleEndian.PutUint64(b[80:], uint64(len(b)))
	for _, x := range u {
		b = binary.LittleEndian.AppendUint16(b, x)
	}
	return b
}

func TestReadWIM(t *testing.T) {
	l, err := readWIM(bytes.NewReader(fakeWIM(`<WIM><TOTALBYTES>9</TOTALBYTES><IMAGE INDEX="6"><NAME>Win11 Pro</NAME><DISPLAYNAME>Windows 11 Pro</DISPLAYNAME><TOTALBYTES>5</TOTALBYTES>
	 <WINDOWS><ARCH>9</ARCH><EDITIONID>Professional</EDITIONID><LANGUAGES><LANGUAGE>de-DE</LANGUAGE><LANGUAGE>en-US</LANGUAGE><DEFAULT>en-US</DEFAULT></LANGUAGES><VERSION><BUILD>26200</BUILD></VERSION></WINDOWS></IMAGE></WIM>`)))
	if err != nil || len(l) != 1 {
		t.Fatal(l, err)
	}
	if i := l[0]; i.Index != 6 || i.Name != "Windows 11 Pro" || i.Arch != "x64" || i.Build != "26200" || strings.Join(i.Languages, " ") != "en-US de-DE" {
		t.Errorf("%+v", i)
	}
	for _, bad := range [][]byte{nil, make([]byte, 300), fakeWIM("<WIM>")[:220]} {
		if _, err := readWIM(bytes.NewReader(bad)); err == nil {
			t.Error("a damaged file was accepted")
		}
	}
}

func windowsServer(t *testing.T) *Server {
	s, _ := testServer(t)
	h := hello(uuidA, proto.ModeHypervisor, macA)
	h.Inventory.MemoryBytes, h.Inventory.Threads, h.Inventory.Firmware = 16<<30, 8, "uefi"
	h.Inventory.Disks = []proto.Disk{{Name: "sda", Path: "/dev/sda", SizeBytes: 1 << 40}, {Name: "sdb", Path: "/dev/sdb", BootDrive: true}}
	o := unattend.Defaults()
	o.ISO = &proto.ISORef{Storage: "s00000001", Path: "win.iso"}
	o.Image = unattend.Image{Index: 6, Name: "Windows 11 Pro", Arch: "x64", Languages: []string{"en-US"}}
	o.Accounts[0].Password = "hunter22"
	if err := s.store.Update(func(st *State) error {
		reg(t, st, h, "")
		st.Storages = []*Storage{{ID: "s00000001", Name: "x", Kind: "nfs", Server: "nas", Share: "/iso"}}
		return saveAnswer(st, &Answer{Name: "Office", Options: o})
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func bootFile(s *Server) string {
	return bootFiles(s.store.Get(), "ff")["clients/uuid-"+uuidA+".ipxe"]
}

func TestDeployment(t *testing.T) {
	s := windowsServer(t)
	api, plain := s.localOnly(s.api()), s.plainHandler()
	a := s.store.Get().Answers[0].ID
	post := func(disk string) int {
		return do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+a+`","disk":"`+disk+`"}`).Code
	}
	for _, bad := range []string{"", "/dev/sdb", "/dev/sdc"} {
		if post(bad) != 400 {
			t.Errorf("drive %q accepted", bad)
		}
	}
	if w := do(t, api, "PATCH", "/api/clients/100", `{"orchestration":"windows"}`); w.Code != 400 {
		t.Error("Windows can be chosen although it is not installed")
	}
	if c := post("/dev/sda"); c != 200 {
		t.Fatal(c)
	}
	if post("/dev/sda") != 400 {
		t.Error("two installations at once")
	}
	c := s.store.Get().client(100)
	if c.Deploy.Stage != DeployWaiting || !strings.Contains(bootFile(s), "orch.mode=hypervisor") {
		t.Fatalf("%+v", c.Deploy)
	}
	req, err := s.installRequest(100)
	if err != nil {
		t.Fatal(err)
	}
	if v := req.Config; v.Firmware != "uefi" || len(v.Disks) != 1 || v.Disks[0].Path != "/dev/sda" || v.MemoryMB != 4096 || req.ISO.Path != "win.iso" ||
		!bytes.Contains(req.Install.Answer, []byte(c.Deploy.ID)) || !bytes.Contains(req.Install.Answer, []byte("<ComputerName>CLIENT-100<")) || bytes.Contains(req.Install.Answer, []byte("set /p")) {
		t.Errorf("%+v", req.Config)
	}

	set := func(stage string) {
		s.updateDeploy(100, c.Deploy.ID, func(_ *Client, d *Deploy) error { d.stage(stage); return nil })
	}
	set(DeployInstalling)
	s.installReport(100, &proto.InstallStatus{ID: "other", State: proto.InstallDone})
	s.installReport(100, &proto.InstallStatus{ID: c.Deploy.ID, State: proto.InstallRunning})
	if s.store.Get().client(100).Deploy.Stage != DeployInstalling {
		t.Error("a report about something else ended the installation")
	}
	esp := "0a1b2c3d-0000-1111-2222-0123456789ab"
	s.installReport(100, &proto.InstallStatus{ID: c.Deploy.ID, State: proto.InstallDone, ESP: esp})
	if b := bootFile(s); !strings.Contains(b, "--uuid "+esp) || strings.Contains(b, "kernel") {
		t.Errorf("the client would not start Windows:\n%s", b)
	}
	if w := do(t, plain, "POST", "/windows/"+strings.Repeat("0", 32)+"/ready", ""); w.Code != 404 {
		t.Error("a wrong key was accepted")
	}
	if w := do(t, plain, "POST", "/windows/"+c.Deploy.Token+"/ready", ""); w.Code != 204 || s.store.Get().client(100).Deploy.Stage != DeployReady {
		t.Error(w.Code)
	}
	if w := do(t, api, "PATCH", "/api/clients/100", `{"orchestration":"qemu-hypervisor"}`); w.Code != 200 || !strings.Contains(bootFile(s), "orch.mode=hypervisor") {
		t.Error("no way back to the hypervisor")
	}
	if w := do(t, api, "PATCH", "/api/clients/100", `{"orchestration":"windows"}`); w.Code != 200 {
		t.Error("no way back to Windows")
	}

	// A power cut in the middle must not start the erasing again.
	if post("/dev/sda") != 200 {
		t.Fatal("no second installation")
	}
	s.updateDeploy(100, s.store.Get().client(100).Deploy.ID, func(_ *Client, d *Deploy) error { d.stage(DeployInstalling); return nil })
	s.deployOnConnect(s.store.Get().client(100), proto.ModeHypervisor, true)
	if d := s.store.Get().client(100).Deploy; d.Stage != DeployFailed || d.Error == "" {
		t.Errorf("%+v", d)
	}
}

func TestAnswerFilesKeepSecrets(t *testing.T) {
	s := windowsServer(t)
	api := s.localOnly(s.api())
	a := s.store.Get().Answers[0].ID
	do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+a+`","disk":"/dev/sda"}`)
	v := do(t, api, "GET", "/api/state", "").Body.String()
	if strings.Contains(v, "hunter22") || strings.Contains(v, s.store.Get().client(100).Deploy.Token) || !strings.Contains(v, `"Office"`) {
		t.Error("the state is wrong or shows a secret")
	}
	if w := do(t, api, "GET", "/api/windows/answers/"+a+"/autounattend.xml", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "ERASE") || strings.Contains(w.Body.String(), "/ready") {
		t.Error("the file for other media must ask for the drive, and not report to this server")
	}
	if w := do(t, api, "DELETE", "/api/windows/answers/"+a, ""); w.Code != 400 {
		t.Error("an answer file in use was removed")
	}
	if w := do(t, api, "DELETE", "/api/storages/s00000001", ""); w.Code != 400 {
		t.Error("a storage in use was removed")
	}
	b, _ := json.Marshal(s.store.Get())
	in, err := decodeState(b)
	if err != nil || checkBackup(in) != nil {
		t.Error("a backup can't be restored:", err, checkBackup(in))
	}
	if w := do(t, api, "POST", "/api/restore", string(b)); w.Code != 200 {
		t.Error(w.Body)
	}
	if d := s.store.Get().client(100).Deploy; d.Stage != DeployFailed {
		t.Error("an installation from an old backup would still erase the drive:", d.Stage)
	}
	if w := do(t, s.webHandler(), "GET", "/api/windows/answers/"+a, ""); w.Code != 401 {
		t.Error("readable without sign-in")
	}
}

func TestLocalScript(t *testing.T) {
	b := localScript("x", &Deploy{BIOSDrive: "0x80"})
	if strings.Index(b, "--drive 0x80") > strings.Index(b, "--drive 0x81") || strings.Contains(b, "%!") {
		t.Error(b)
	}
	if b = localScript("x", nil); strings.Index(b, "--drive 0x81") > strings.Index(b, "--drive 0x80") || strings.Contains(b, "--uuid") {
		t.Error(b)
	}
}
