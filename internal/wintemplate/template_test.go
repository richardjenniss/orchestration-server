package wintemplate

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

const sample = "\ufeff" + `{"kind":"source","data":{"host":"FILES","os":"Windows Server 2019 Standard","build":"17763","domain":"old.example.com","netbios":"OLD","address":"10.77.0.20","addresses":["10.77.0.20","192.168.50.1"],"read":"2027-01-02T10:00:00Z"}}
{"kind":"note","name":"The files are not in the template."}
{"kind":"scope","name":"192.168.50.0","data":{"label":"Lab","mask":"255.255.255.0","start":"192.168.50.100","end":"192.168.50.200","lease":28800,"active":true,"options":[{"id":3,"value":"192.168.50.1"}],"excluded":[["192.168.50.110","192.168.50.120"]],"reserved":{"ip":"192.168.50.150","client":"aa-bb-cc-dd-ee-ff","name":"printer","type":"Both"}}}
{"kind":"share","name":"Office","data":{"path":"D:\\Shares\\Office","access":[{"account":"OLD\\Staff","right":"Change"},{"account":"S-1-5-32-544","right":"Full"}],"rights":[{"account":"OLD\\Staff","rights":"Modify, Synchronize","applies":"ContainerInherit, ObjectInherit","spread":"None"}]}}
{"kind":"feature","name":"DHCP","data":{}}
{"kind":"feature","name":"FS-SMB1","data":{}}
{"kind":"setting","name":"timezone","data":{"value":"UTC"}}
{"kind":"zone","name":"old.example.com","data":{"type":"Primary","ad":false,"update":"None","records":[{"name":"www","type":"A","data":"10.77.0.20","ttl":3600}]}}
{"kind":"radius","name":"AP","data":{"address":"10.77.0.30"}}
{"kind":"program","name":"7-Zip","data":{"version":"24.09","publisher":"Igor Pavlov"}}
{"kind":"hardware","name":"Computer","data":{"maker":"Dell Inc.","model":"PowerEdge R650","serial":"ABC123","version":"","date":"","size":"64 GB","detail":"UUID 1"}}
{"kind":"end"}
`

func all(*Item) bool { return true }

func read(t *testing.T, s string) *Template {
	t.Helper()
	x, err := Parse(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func item(t *testing.T, x *Template, key string) *Item {
	t.Helper()
	i := slices.IndexFunc(x.Items, func(i *Item) bool { return i.Key() == key })
	if i < 0 {
		t.Fatalf("%s is missing", key)
	}
	return x.Items[i]
}

func TestParse(t *testing.T) {
	x := read(t, sample)
	if x.Source.Host != "FILES" || len(x.Items) != 9 || len(x.Notes) < 1 {
		t.Fatalf("%+v", x)
	}
	// What others need comes first.
	if x.Items[0].Kind != "feature" || x.Items[len(x.Items)-1].Kind != "hardware" {
		t.Error("wrong order")
	}
	// The hardware is in the list, but no other server gets it or differs by it.
	if i := item(t, x, "hardware/computer"); i.Replays() || len(i.Facts()) != 5 || len(Compare(x, read(t, strings.Replace(sample, "R650", "R750", 1)), all)) != 0 {
		t.Errorf("%+v", i.Facts())
	}
	b, err := x.Pack()
	if err != nil {
		t.Fatal(err)
	}
	y, err := Unpack(b)
	if err != nil {
		t.Fatal(err)
	}
	if d := Compare(x, y, all); len(d) != 0 {
		t.Errorf("a saved template is not the same: %+v", d)
	}
	for _, i := range x.Items {
		if i.Title() == "" || i.Part() == "" {
			t.Errorf("%+v has no title or part", i)
		}
	}
	if !item(t, x, "feature/fs-smb1").Careful() || item(t, x, "feature/dhcp").Careful() {
		t.Error("the wrong features are left out")
	}
}

func TestParseRefuses(t *testing.T) {
	cut := strings.Replace(sample, `{"kind":"end"}`, "", 1)
	for _, s := range []string{"", "hello", cut, strings.Replace(sample, `"radius"`, `"unheard-of"`, 1)} {
		if _, err := Parse(strings.NewReader(s)); err == nil {
			t.Errorf("took %.30q", s)
		}
	}
	// A bad item is left out, and the rest stays.
	x := read(t, strings.Replace(sample, `"start":"192.168.50.100"`, `"start":"'; Remove-Item C:"`, 1))
	if slices.ContainsFunc(x.Items, func(i *Item) bool { return i.Kind == "scope" }) || len(x.Items) != 8 {
		t.Error("a bad range was taken")
	}
}

func TestMap(t *testing.T) {
	x := read(t, sample)
	if d := x.Drives(all); !slices.Equal(d, []string{"D"}) {
		t.Error(d)
	}
	if n := x.Needs(func(i *Item) bool { return i.Kind == "share" || i.Kind == "scope" }); !slices.Contains(n, "FS-FileServer") || !slices.Contains(n, "DHCP") || slices.Contains(n, "DNS") {
		t.Error(n)
	}
	if r := x.Radius(all); len(r) != 1 || r[0] != [2]string{"AP", "10.77.0.30"} {
		t.Error(r)
	}
	if n := x.Networks(all); n["192.168.50.0"] != "192.168.50.0/24" {
		t.Error(n)
	}
	m := &Mapping{NetBIOS: [2]string{"OLD", "NEW"}, Domain: [2]string{"old.example.com", "new.example.com"}, Drives: map[string]string{"D": "C"}, Addresses: map[string]string{"10.77.0.20": "10.77.0.44", "192.168.50.1": "192.168.50.9"}}
	var b bytes.Buffer
	x.Map(m).Write(&b, all)
	s := b.String()
	for _, want := range []string{`C:\\Shares\\Office`, `NEW\\Staff`, "S-1-5-32-544", `"name":"new.example.com"`, "10.77.0.44", "192.168.50.9", "192.168.50.100"} {
		if !strings.Contains(s, want) {
			t.Errorf("no %s", want)
		}
	}
	for _, old := range []string{`OLD\\`, `D:\\`} {
		if strings.Contains(s, old) {
			t.Errorf("still %s", old)
		}
	}
	if !strings.Contains(x.Items[0].Kind, "feature") || item(t, x, "share/office") == nil {
		t.Error("the template itself was changed")
	}
}

func TestCompare(t *testing.T) {
	x := read(t, sample)
	y := read(t, strings.NewReplacer(`"end":"192.168.50.200"`, `"end":"192.168.50.220"`, `{"kind":"feature","name":"DHCP","data":{}}`, `{"kind":"feature","name":"DNS","data":{}}`).Replace(sample))
	got := map[string]Diff{}
	for _, d := range Compare(x, y, func(i *Item) bool { return i.Kind != "radius" }) {
		got[d.Key] = d
	}
	if len(got) != 3 || got["feature/dhcp"].State != Missing || got["feature/dns"].State != Extra {
		t.Fatalf("%+v", got)
	}
	d := got["scope/192.168.50.0"]
	if d.State != Differs || len(d.Changes) != 1 || !strings.Contains(d.Changes[0].Want, "200") || !strings.Contains(d.Changes[0].Have, "220") {
		t.Errorf("%+v", d)
	}
}

func TestReadScript(t *testing.T) {
	s := ReadScript("10.77.0.1")
	if !strings.HasPrefix(s, "$Server = '10.77.0.1'\n") {
		t.Error(s[:40])
	}
	// It only reads. These words would change something.
	for _, w := range []string{"Install-", "Uninstall-", "Restart-", "Stop-Service", "Enable-", "Disable-", "New-LocalUser", "Set-Ad", "Set-Dhcp", "Set-Dns", "Set-ItemProperty"} {
		if strings.Contains(s, w) {
			t.Errorf("it has %s", w)
		}
	}
}
