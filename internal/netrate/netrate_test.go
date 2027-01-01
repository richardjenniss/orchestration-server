//go:build linux

package netrate

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	r := New()
	r.sys = t.TempDir()
	put := func(f, s string) {
		p := filepath.Join(r.sys, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("testnic0/device", "")
	put("testnic0/address", "aa:bb:cc:00:00:01")
	put("testnic0/carrier", "1")
	put("testnic0/statistics/rx_bytes", "1000")
	put("testnic0/statistics/tx_bytes", "5000")
	put("br0/address", "aa:bb:cc:00:00:02") // no device, so it is not hardware
	l := r.Read()
	if len(l) != 1 || l[0].RxPS != 0 || !l[0].Up || l[0].MAC != "aa:bb:cc:00:00:01" {
		t.Fatalf("%+v", l)
	}
	s := r.last["testnic0"]
	s.at = time.Now().Add(-10 * time.Second)
	r.last["testnic0"] = s
	put("testnic0/statistics/rx_bytes", "101000")
	put("testnic0/statistics/tx_bytes", "10") // the counter started again
	l = r.Read()
	if l[0].RxPS < 9900 || l[0].RxPS > 10100 || l[0].TxPS != 0 {
		t.Fatalf("%+v", l)
	}
}
