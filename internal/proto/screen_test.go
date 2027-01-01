package proto

import (
	"fmt"
	"testing"
)

func TestScreenSize(t *testing.T) {
	for _, c := range []struct{ setting, monitor, want string }{
		{"1680x1050", "3840x2160", "1680x1050"}, {"", "1920x1080", DefaultScreen}, {"no", "", DefaultScreen},
		{ScreenAuto, "", DefaultScreen}, {ScreenFull, "garbage", DefaultScreen}, {ScreenAuto, "0x0", DefaultScreen},
		{ScreenAuto, "1920x1080", "1920x1080"}, {ScreenAuto, "2560x1440", "2560x1440"}, {ScreenAuto, "3440x1440", "3440x1440"},
		{ScreenAuto, "3840x2160", "1920x1080"}, {ScreenFull, "3840x2160", "3840x2160"}, {ScreenAuto, "2160x3840", "1080x1920"},
		{ScreenFull, "5120x2880", "2560x1440"}, {ScreenFull, "7680x4320", "3840x2160"}, {ScreenAuto, "1080x1920", "1080x1920"},
	} {
		w, h := ScreenSize(c.setting, c.monitor)
		if got := fmt.Sprintf("%dx%d", w, h); got != c.want {
			t.Errorf("%s on %s: %s, want %s", c.setting, c.monitor, got, c.want)
		}
	}
}

func TestRunning(t *testing.T) {
	one := Status{VM: VMStatus{State: VMRunning, VMID: "a"}} // from an older client
	if l := one.Running(); len(l) != 1 || one.RunsVM("a") == nil || one.RunsVM("") != nil {
		t.Error(l)
	}
	two := Status{VM: one.VM, VMs: []VMStatus{{State: VMStopped, LastError: "x"}, {State: VMRunning, VMID: "a"}, {State: VMPaused, VMID: "b"}}}
	if l := two.Running(); len(l) != 2 || two.RunsVM("b") == nil || two.RunsVM("") != nil {
		t.Error(l)
	}
	if (*Status)(nil).Running() != nil || (&Status{}).Running() != nil {
		t.Error("nothing runs")
	}
}
