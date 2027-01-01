package unattend

import (
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

// The drive must not be touched before the administrator continues, and the
// drivers must be added before the temporary VM ends.
func TestDriversAndPause(t *testing.T) {
	o := sample()
	b := &builder{o: &o}
	has := func(g Target, parts ...string) {
		t.Helper()
		s, at := strings.Join(b.peLines(g), "\n"), 0
		for _, p := range parts {
			i := strings.Index(s[at:], p)
			if i < 0 {
				t.Fatalf("%q is missing or too early", p)
			}
			at += i
		}
	}
	has(Target{Marker: "0123abcd", Pause: true}, proto.ContinueFile, "goto :wait", "diskpart.exe /s", "/Apply-Image", "/Add-Driver", "wpeutil.exe shutdown")
	has(Target{Marker: "0123abcd", Drivers: true}, "/Apply-Image", "/Add-Driver", "wpeutil.exe shutdown")
	if s := strings.Join(b.peLines(Target{Marker: "0123abcd"}), "\n"); strings.Contains(s, "/Add-Driver") || strings.Contains(s, ":wait") {
		t.Error("drivers or a pause without being asked for")
	}
}

func TestServer(t *testing.T) {
	make := func() Options {
		o := ServerDefaults()
		o.ISO = &proto.ISORef{Storage: "s1", Path: "server.iso"}
		o.Image = Image{Index: 4, Name: "Windows Server 2025 Datacenter", Edition: "ServerDatacenter", Arch: "x64", Build: "26100.1742", Languages: []string{"en-US"}}
		o.AdminPassword = "Passw0rd!"
		return o
	}
	o := make()
	o.Tweaks, o.Server.Features = []string{"remoteDesktop"}, []string{}
	o.Accounts = []Account{{Name: "anna", Admin: true}}
	_, s := render(t, o, Target{ClientName: "srv", Marker: "0123abcd", Agent: "x"})
	if !strings.Contains(s, publicKeys["ServerDatacenter"]) || strings.Contains(s, "anna") {
		t.Error("the key is missing, or there is another account")
	}
	o.Image.Edition += "Eval"
	if _, s = render(t, o, Target{ClientName: "srv"}); strings.Contains(s, publicKeys["ServerDatacenter"]) {
		t.Error("the trial gets a key that is not for it")
	}
	o.Server.Features = []string{"NET-Framework-Core"}
	if !slices.ContainsFunc((&builder{o: &o}).peLines(Target{}), func(l string) bool { return strings.Contains(l, "orch-sxs") }) {
		t.Error("the files of .NET 3.5 are not copied")
	}
	for name, change := range map[string]func(*Options){
		"weak password":    func(o *Options) { o.AdminPassword = "password" },
		"no password":      func(o *Options) { o.AdminPassword = "" },
		"setting of a PC":  func(o *Options) { o.Tweaks = []string{"hideEdgeFre"} },
		"RDS on Core":      func(o *Options) { o.Image.Core, o.Server.RDS = true, &winserver.RDS{Mode: "device"} },
		"unfinished setup": func(o *Options) { o.Server.CA = &winserver.CA{} },
	} {
		o := make()
		change(&o)
		if o.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
