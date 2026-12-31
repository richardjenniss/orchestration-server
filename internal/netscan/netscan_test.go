package netscan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// fakeSwitch is a Cisco small business switch with 24 copper and 4 SFP+ ports,
// a VLAN and one address.
func fakeSwitch() (r recording) {
	add := func(oid string, v any) {
		if s, ok := v.(string); ok {
			v = []byte(s)
		} else if n, ok := v.(int); ok {
			v = int64(n)
		}
		r = append(r, entry{oid, v})
	}
	r = append(r, entry{mib2 + "1.2.0", ent + "9.6.1.95.24.6"})
	add(mib2+"1.1.0", "SG350X-24P 24-Port Gigabit PoE Stackable Managed Switch")
	add(mib2+"1.5.0", "sw1")
	const i2, ix, e = mib2 + "2.2.1.", mib2 + "31.1.1.1.", mib2 + "47.1.1.1.1."
	for i := 1; i <= 28; i++ {
		name, mbit := fmt.Sprintf("gi1/0/%d", i), 1000
		if i > 24 {
			name, mbit = fmt.Sprintf("te1/0/%d", i-24), 10000
		}
		n := fmt.Sprint(".", i)
		add(i2+"2"+n, name)
		add(i2+"3"+n, 6)
		add(i2+"6"+n, []byte{0xaa, 0, 0, 0, 0, byte(i)})
		add(i2+"7"+n, 1)
		add(i2+"8"+n, 1+i%2)
		add(ix+"1"+n, name)
		add(ix+"15"+n, mbit)
		add(mib2+"17.1.4.1.2"+n, i)
	}
	add(i2+"3.100", 53)
	add(i2+"2.100", "Vlan20")
	r = append(r, entry{mib2 + "4.20.1.2.10.0.0.2", int64(100)})
	const q = mib2 + "17.7.1.4."
	add(q+"3.1.1.20", "Office")
	add(q+"3.1.2.20", []byte{0xc0, 0, 0, 0}) // ports 1 and 2
	add(q+"3.1.4.20", []byte{0x40, 0, 0, 0}) // port 2 without a tag
	add(e+"5.1", 3)
	add(e+"11.1", "DNI1")
	add(e+"13.1", "SG350X-24P-K9")
	return r
}

func scanFake(t *testing.T) *Device {
	t.Helper()
	d, err := (&scanner{source: fakeSwitch(), ctx: context.Background()}).scan("10.0.0.2", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func count(d *Device, socket string) (n int) {
	for _, p := range d.Ports {
		if p.Socket == socket {
			n++
		}
	}
	return n
}

func TestScan(t *testing.T) {
	d := scanFake(t)
	if d.Name != "sw1" || d.Manufacturer != "Cisco" || d.Serial != "DNI1" || d.Model != "SG350X-24P-K9" || d.VLANs[20] != "Office" || len(d.Ports) != 29 {
		t.Fatalf("%+v", d)
	}
	a, b := d.Ports[0], d.Ports[1]
	if tagged, ok := a.VLANs[20]; !ok || !tagged || a.MAC != "aa:00:00:00:00:01" || a.Mbit != 1000 {
		t.Errorf("%+v", a)
	}
	if tagged, ok := b.VLANs[20]; !ok || tagged {
		t.Errorf("%+v", b)
	}
	if v := d.Ports[28]; v.Role != Virtual || !slices.Equal(v.IPs, []string{"10.0.0.2"}) {
		t.Errorf("%+v", v)
	}
}

func TestBuiltInSockets(t *testing.T) {
	d := scanFake(t)
	x, err := (&Library{Offline: true}).Lookup(context.Background(), d, "")
	if err != nil {
		t.Fatal(err)
	}
	if count(x, "RJ45")+count(x, "SFP+") != 28 || len(x.Reference) != 1 {
		t.Errorf("%d RJ45, %d SFP+, %q", count(x, "RJ45"), count(x, "SFP+"), x.Reference)
	}
	if count(d, "RJ45") != 0 {
		t.Error("the lookup changed the scan itself")
	}
}

type web map[string]string

func (w web) RoundTrip(r *http.Request) (*http.Response, error) {
	b, ok := w[r.URL.String()]
	code := 200
	if !ok {
		code = 404
	}
	return &http.Response{StatusCode: code, Status: fmt.Sprint(code), Body: io.NopCloser(strings.NewReader(b)), Request: r}, nil
}

func TestOnlineSockets(t *testing.T) {
	tree := func(path, sha string) string {
		b, _ := json.Marshal(map[string]any{"tree": []map[string]string{{"path": path, "sha": sha}}})
		return string(b)
	}
	file := "manufacturer: Cisco\nmodel: SG350X-24P\npart_number: SG350X-24P-K9\ninterfaces:\n"
	for i := 1; i <= 28; i++ {
		name, kind := fmt.Sprintf("GigabitEthernet1/0/%d", i), "1000base-t"
		if i > 24 {
			name, kind = fmt.Sprintf("TenGigabitEthernet1/0/%d", i-24), "10gbase-x-xfp # not what the built-in copy says"
		}
		file += fmt.Sprintf("  - name: %s\n    type: %s\n", name, kind)
	}
	w := web{treesURL + "master": tree("device-types", "a"), treesURL + "a": tree("Cisco", "b"), treesURL + "b": tree("SG350X-24P-K9.yaml", "c"),
		rawURL + "device-types/Cisco/SG350X-24P-K9.yaml": file}
	d := scanFake(t)
	x, err := (&Library{HTTP: &http.Client{Transport: w}}).Lookup(context.Background(), d, "")
	if err != nil || count(x, "RJ45") != 24 || count(x, "XFP") != 4 || len(x.Notes) != 0 {
		t.Errorf("%v: %d RJ45, %d XFP, %q", err, count(x, "RJ45"), count(x, "XFP"), x.Notes)
	}
	x, err = (&Library{HTTP: &http.Client{Transport: web{}}}).Lookup(context.Background(), d, "")
	if err != nil || count(x, "RJ45") < 24 || len(x.Notes) != 1 {
		t.Errorf("without internet: %v: %d RJ45, %q", err, count(x, "RJ45"), x.Notes)
	}
}

func TestAccess(t *testing.T) {
	for _, a := range []Access{{Address: "10.0.0.2", Version: "2c", Community: "public"}, {Address: "sw.lan", Version: "3", User: "u"},
		{Address: "fe80::1", Version: "3", User: "u", AuthProto: "SHA", AuthKey: "12345678", PrivProto: "AES-128", PrivKey: "12345678"}} {
		if err := a.Validate(); err != nil || a.Port != 161 {
			t.Errorf("%+v: %v", a, err)
		}
	}
	for _, a := range []Access{{Version: "2c", Community: "public"}, {Address: "10.0.0.2"}, {Address: "10.0.0.2", Version: "2c"}, {Address: "a b", Version: "2c", Community: "x"},
		{Address: "10.0.0.2", Version: "3"}, {Address: "10.0.0.2", Version: "3", User: "u", AuthProto: "SHA", AuthKey: "short"}, {Address: "10.0.0.2", Version: "3", User: "u", AuthProto: "ROT13", AuthKey: "12345678"}} {
		if a.Validate() == nil {
			t.Errorf("%+v accepted", a)
		}
	}
}
