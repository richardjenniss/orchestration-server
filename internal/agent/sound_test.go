package agent

import "testing"

func TestPickSound(t *testing.T) {
	const (
		analog = "00-00: ALC892 Analog : ALC892 Analog : playback 1 : capture 1\n"
		hdmi   = "01-03: HDMI 0 : HDMI 0 : playback 1\n"
		usb    = "02-00: USB Audio : USB Audio : playback 1 : capture 1\n"
		mic    = "03-00: USB Audio : USB Audio : capture 1\n"
	)
	for in, want := range map[string]*soundOutput{
		"": nil, mic: nil, hdmi: {1, 3, "HDMI 0"}, hdmi + analog: {0, 0, "ALC892 Analog"}, analog + hdmi + usb + mic: {2, 0, "USB Audio"},
	} {
		got := pickSound(in, "playback")
		if (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}
