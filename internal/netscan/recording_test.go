package netscan

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// recording plays back a walk of a real device in snmpsim's format:
// object|type|value, one on each line.
type recording []entry

func openRecording(t *testing.T, path string) recording {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var r recording
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		p := strings.SplitN(sc.Text(), "|", 3)
		if len(p) != 3 {
			continue
		}
		var v value
		switch p[1] {
		case "2", "65", "66", "67", "70":
			n, _ := strconv.ParseInt(strings.TrimSpace(p[2]), 10, 64)
			v = n
		case "4", "68":
			v = []byte(p[2])
		case "4x", "64x", "68x":
			b, _ := hex.DecodeString(p[2])
			v = b
		case "64":
			a, _ := netip.ParseAddr(p[2])
			v = a.AsSlice()
		case "6":
			v = strings.TrimPrefix(p[2], ".")
		default:
			continue
		}
		r = append(r, entry{p[0], v})
	}
	slices.SortStableFunc(r, func(a, b entry) int { return slices.Compare(numbers(a.index), numbers(b.index)) })
	return r
}

func (r recording) get(oid string) (value, error) {
	for _, e := range r {
		if e.index == oid {
			return e.v, nil
		}
	}
	return nil, nil
}

func (r recording) walk(base string) (out []entry, err error) {
	for _, e := range r {
		if i, ok := strings.CutPrefix(e.index, base+"."); ok {
			out = append(out, entry{i, e.v})
		}
	}
	return out, nil
}

func scanRecording(t *testing.T, path string) (*Device, error) {
	t.Helper()
	s := &scanner{source: openRecording(t, path), ctx: context.Background()}
	d, err := s.scan("192.0.2.1", func(string) {})
	if err != nil {
		return nil, err
	}
	l := &Library{Offline: true}
	return l.Lookup(context.Background(), d, "")
}

// TestExport writes the results for a folder of recordings, to compare them
// with another program's.
func TestExport(t *testing.T) {
	in, out := os.Getenv("SNMPREC_DIR"), os.Getenv("SNMPREC_OUT")
	if in == "" || out == "" {
		t.Skip("set SNMPREC_DIR and SNMPREC_OUT to use this")
	}
	files, _ := filepath.Glob(in + "/*.snmprec")
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			t.Parallel()
			d, err := scanRecording(t, f)
			var v any = d
			if err != nil {
				v = map[string]string{"error": err.Error()}
			}
			b, _ := json.Marshal(v)
			os.WriteFile(filepath.Join(out, filepath.Base(f)+".json"), b, 0o644)
		})
	}
}
