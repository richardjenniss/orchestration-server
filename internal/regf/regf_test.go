package regf_test

import (
	"math/rand/v2"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/regf"
	"github.com/richardjenniss/orchestration-server/internal/regf/regftest"
)

func sample() []byte {
	return regftest.Build(regftest.Key{Name: "ROOT", Keys: []regftest.Key{
		regftest.Path([]string{"Software", "Vendor"}, regftest.Key{Name: "App",
			Values: map[string]any{"Name": " Käse 7 ", "Build": uint32(26100), "Short": "a", "Raw": []byte{1, 2, 3, 4, 5}}}),
		{Name: "Empty"}}})
}

func walk(k regf.Key, depth int) {
	if depth > 10 {
		return
	}
	k.Name()
	for _, n := range []string{"Name", "Build", "Short", "Raw", "Missing"} {
		k.Text(n)
		k.Number(n)
	}
	k.Subkeys(func(s regf.Key) bool { walk(s, depth+1); return true })
}

func TestHive(t *testing.T) {
	h, err := regf.Parse(sample())
	if err != nil {
		t.Fatal(err)
	}
	k := h.Key(`software\VENDOR\app`)
	if n, ok := k.Number("build"); k.Text("NAME") != "Käse 7" || k.Text("Short") != "a" || !ok || n != 26100 {
		t.Errorf("%q %q %d %v", k.Text("NAME"), k.Text("Short"), n, ok)
	}
	if v, ok := k.Value("Raw"); !ok || len(v.Data) != 5 || k.Text("Raw") != "" {
		t.Errorf("%+v", v)
	}
	if h.Key(`Software\Nothing\App`).Exists() || h.Key("Empty").Text("x") != "" {
		t.Error("found what isn't there")
	}
}

// A damaged file may read wrong, but it must not end the program.
func TestDamagedHive(t *testing.T) {
	good := sample()
	for _, b := range [][]byte{nil, []byte("regf"), good[:4096], good[:5000]} {
		if h, err := regf.Parse(b); err == nil {
			walk(h.Root(), 0)
		}
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		b := append([]byte{}, good...)
		for range 1 + r.IntN(6) {
			b[4096+r.IntN(len(b)-4096)] = byte(r.UintN(256))
		}
		if h, err := regf.Parse(b); err == nil {
			walk(h.Root(), 0)
		}
	}
}
