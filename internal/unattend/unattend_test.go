package unattend

import (
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func sample() Options {
	o := Defaults()
	o.ISO = &proto.ISORef{Storage: "s1", Path: "win11.iso"}
	o.Image = Image{Index: 6, Name: "Windows 11 Pro", Edition: "Professional", Arch: "x64", Languages: []string{"en-US"}}
	return o
}

func everything() Options {
	o := sample()
	o.Locales = []Locale{{"de-CH", "00000807"}, {"en-GB", "00000809"}}
	o.TimeZone, o.KeyMode, o.Key = "W. Europe Standard Time", "own", "vk7jg-nphtm-c97jm-9mpgt-3v66t"
	o.NameMode, o.ComputerName, o.Compact, o.NoDefender = "custom", "DESK-7", true, true
	o.Accounts = []Account{{Name: "Zoë", Display: `Zoë "Z" <O'Neil>`, Password: `p&ss<'"%\`, Admin: true}, {Name: "guest1"}}
	o.PasswordDays, o.LockoutMode = 90, "custom"
	o.Wifi = Wifi{Mode: "profile", SSID: `Rich's "net" $x`, Hidden: true, Security: "wpa3", Password: "a<b>&c'd\"e"}
	o.Hidden, o.Search, o.Effects, o.NumLock, o.CapsLock = "showSystem", "icon", "performance", "on", "ignore"
	o.Theme.Custom, o.Wallpaper = true, "#112233"
	o.DesktopIcons, o.StartFolders = []string{"ThisPC"}, []string{"Settings", "Documents"}
	for _, t := range tweaks {
		o.Tweaks = append(o.Tweaks, t.ID)
	}
	for _, a := range cat.Apps {
		o.Remove = append(o.Remove, a.ID)
	}
	o.Scripts = []Script{{"system", "ps1", "'hello';"}, {"firstLogon", "cmd", "@echo off\necho 100%% & rem é"}, {"userOnce", "reg", "[HKEY_CURRENT_USER\\Software\\X]\n\"a\"=dword:1"}, {"defaultUser", "ps1", "1"}}
	return o
}

type doc struct {
	Settings []struct {
		Pass string   `xml:"pass,attr"`
		Path []string `xml:"component>RunSynchronous>RunSynchronousCommand>Path"`
		Name string   `xml:"component>ComputerName"`
	} `xml:"settings"`
	Files []struct {
		Path string `xml:"path,attr"`
		Text string `xml:",chardata"`
	} `xml:"Extensions>File"`
}

func render(t *testing.T, o Options, g Target) (doc, string) {
	t.Helper()
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := Render(&o, g)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range b {
		if c > 126 {
			t.Fatal("the file has bytes outside ASCII")
		}
	}
	d := xml.NewDecoder(strings.NewReader(string(b)))
	for {
		if _, err := d.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	var x doc
	if err := xml.Unmarshal(b, &x); err != nil {
		t.Fatal(err)
	}
	return x, string(b)
}

func TestRender(t *testing.T) {
	target := Target{ClientName: "client-101", Marker: "0123abcd", ReportURL: "http://10.77.0.1/windows/x/ready"}
	for name, o := range map[string]Options{"simple": sample(), "everything": everything()} {
		x, raw := render(t, o, target)
		if len(x.Settings) != 3 || x.Settings[0].Pass != "windowsPE" || len(x.Settings[0].Path) < 10 {
			t.Fatalf("%s: unexpected structure", name)
		}
		if strings.Contains(raw, "p&amp;ss") {
			t.Error("a password is readable in the file")
		}
		if dir := os.Getenv("UNATTEND_OUT"); dir != "" { // for checks with other tools
			os.WriteFile(filepath.Join(dir, name+".xml"), []byte(raw), 0o600)
		}
	}
}

// The temporary VM must not start from the ISO again, which would erase the
// drive again. A computer that runs the file by itself must restart.
func TestPEEnd(t *testing.T) {
	o := everything()
	b := &builder{o: &o}
	for marker, want := range map[string]string{"0123abcd": "wpeutil.exe shutdown", "": "wpeutil.exe reboot"} {
		all := strings.Join(b.peLines(Target{Marker: marker}), "\n")
		if !strings.Contains(all, want+"\ngoto :eof") || strings.Contains(all, "wpeutil.exe reboot") == (marker != "") {
			t.Errorf("marker %q: wrong end", marker)
		}
	}
}

// The commands for Windows PE must recreate the script line by line.
func TestPEScript(t *testing.T) {
	o := everything()
	b := &builder{o: &o}
	lines := b.peLines(Target{Marker: "0123abcd"})
	cmds, err := writeInPE(peScript, lines)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range cmds {
		if len(c) > maxCommand {
			t.Errorf("too long: %s", c)
		}
		c = strings.TrimSuffix(strings.TrimPrefix(c, `cmd.exe /c >>X:\pe.cmd (`), ")")
		cur, esc := "", false
		for _, r := range c + "&" {
			switch {
			case esc:
				cur, esc = cur+string(r), false
			case r == '^':
				esc = true
			case r == '&':
				got = append(got, strings.TrimPrefix(cur, "echo:"))
				cur = ""
			default:
				cur += string(r)
			}
		}
	}
	if strings.Join(got, "\n") != strings.Join(lines, "\n") {
		t.Errorf("got:\n%s", strings.Join(got, "\n"))
	}
	s := strings.Join(lines, "\n")
	if strings.Contains(s, "set /p") || !strings.Contains(s, "/Index:6 ") {
		t.Error("the drive or edition is not fixed")
	}
	if s = strings.Join(b.peLines(Target{AskDisk: true}), "\n"); !strings.Contains(s, "set /p") || strings.Contains(s, "orchestration.txt") {
		t.Error("a downloaded file must ask for the drive")
	}
}

func TestComputerName(t *testing.T) {
	for in, want := range map[string]string{"client-101": "CLIENT-101", "a-very-long-client-name": "A-VERY-LONG-CLI", "12345": "", "": ""} {
		if x, _ := render(t, sample(), Target{ClientName: in}); x.Settings[1].Name != want {
			t.Errorf("%q gives %q, want %q", in, x.Settings[1].Name, want)
		}
	}
}

func TestValidate(t *testing.T) {
	for name, change := range map[string]func(*Options){
		"no ISO":         func(o *Options) { o.ISO = nil },
		"path escape":    func(o *Options) { o.ISO.Path = "../x" },
		"no edition":     func(o *Options) { o.Image.Index = 0 },
		"ARM":            func(o *Options) { o.Image.Arch = "arm64" },
		"language":       func(o *Options) { o.Language = "de-DE" },
		"key":            func(o *Options) { o.KeyMode, o.Key = "own", "123" },
		"computer name":  func(o *Options) { o.NameMode, o.ComputerName = "custom", "12345" },
		"no admin":       func(o *Options) { o.Accounts[0].Admin = false },
		"reserved user":  func(o *Options) { o.Accounts[0].Name = "Guest" },
		"same user":      func(o *Options) { o.Accounts = append(o.Accounts, Account{Name: "ADMIN"}) },
		"Wi-Fi password": func(o *Options) { o.Wifi = Wifi{Mode: "profile", SSID: "x", Security: "wpa2", Password: "short"} },
		"tweak":          func(o *Options) { o.Tweaks = []string{"x"} },
		"app":            func(o *Options) { o.Remove = []string{"x"} },
		"empty script":   func(o *Options) { o.Scripts = []Script{{"system", "ps1", " "}} },
		"color":          func(o *Options) { o.Wallpaper = "red'; rm" },
		"control":        func(o *Options) { o.Accounts[0].Password = "a\x01" },
	} {
		o := sample()
		change(&o)
		if o.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
