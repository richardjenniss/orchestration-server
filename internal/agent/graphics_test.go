package agent

import "testing"

func TestKernelReason(t *testing.T) {
	log := `[ 1.0] amdgpu 0000:05:00.0: Direct firmware load for amdgpu/x.bin failed with error -2
[ 1.1] r8169 0000:03:00.0: something else
[ 1.2] amdgpu 0000:05:00.0: Fatal error during GPU init
[ 1.3] amdgpu 0000:05:00.0: Fatal error during GPU init
`
	if s := kernelReason(log, "0000:05:00.0"); s != "Direct firmware load for amdgpu/x.bin failed with error -2, Fatal error during GPU init" {
		t.Error(s)
	}
	if s := kernelReason(log, "0000:09:00.0"); s != "" {
		t.Error(s)
	}
}

// The first reason counts: without the files from the server, the driver can't be found either.
func TestDriverFailed(t *testing.T) {
	defer driverError.Store("")
	driverError.Store("")
	for _, why := range []string{"", "the server answered 404", "module not found"} {
		driverFailed(why)
	}
	if e := driverError.Load(); e != "the server answered 404" {
		t.Error(e)
	}
}

func TestHasDriver(t *testing.T) {
	for l, want := range map[string]bool{"": false, "radeonfb\n": false, "radeonfb\nradeon\namdgpu\n": true, "i915\n": true} {
		if hasDriver(l) != want {
			t.Error(l)
		}
	}
}
