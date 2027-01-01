package agent

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type soundOutput struct {
	card, device int
	name         string
}

var pcmRE = regexp.MustCompile(`^(\d+)-(\d+): (.*?) : (.*?) : (.*)$`)

// pickSound chooses where the sound goes, or with "capture" the microphone,
// from the list in /proc/asound/pcm. USB speakers or a headset were plugged in on purpose, so
// they come first, then the jacks and built-in speakers. Sound over HDMI comes
// last, because it needs the graphics card's own driver, which isn't loaded.
func pickSound(s, dir string) *soundOutput {
	var best *soundOutput
	top := 0
	for _, l := range strings.Split(s, "\n") {
		m := pcmRE.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil || !strings.Contains(m[5], dir) {
			continue
		}
		score, n := 2, strings.ToLower(m[3])
		switch {
		case strings.Contains(n, "usb"):
			score = 4
		case strings.Contains(n, "analog"):
			score = 3
		case strings.Contains(n, "hdmi") || strings.Contains(n, "displayport"):
			score = 1
		}
		if score > top {
			top, best = score, &soundOutput{name: strings.TrimSuffix(m[3], " (*)")}
			best.card, _ = strconv.Atoi(m[1])
			best.device, _ = strconv.Atoi(m[2])
		}
	}
	return best
}

// soundArgs gives the VM a sound card that plays on the client.
// With several VMs, ALSA mixes what they play. Otherwise the VM has the sound
// output for itself, which works with more devices.
func soundArgs(ctx context.Context, several bool) ([]string, string) {
	out := pickSound(readFile("/proc/asound/pcm"), "playback")
	if out == nil {
		return nil, ""
	}
	run(ctx, "alsactl", "init", fmt.Sprint(out.card)) // Linux starts with every output muted
	dev := fmt.Sprintf("plughw:%d,%d", out.card, out.device)
	if several {
		dev = fmt.Sprintf("plug:'dmix:%d,%d'", out.card, out.device)
	}
	return []string{"-audiodev", jsonArg(obj{"driver": "alsa", "id": "snd", "out": obj{"dev": dev}}),
		"-device", "ich9-intel-hda", "-device", "hda-output,audiodev=snd"}, out.name
}
