package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// playChime lets the client sound like a doorbell.
func playChime(ctx context.Context) error {
	out := pickSound(readFile("/proc/asound/pcm"), "playback")
	if out == nil {
		return errors.New("this client has no sound output")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	trace.Plain(ctx, "alsactl", "init", fmt.Sprint(out.card)).Run() // Linux starts with every output muted
	var said []byte
	for _, dev := range []string{fmt.Sprintf("plug:'dmix:%d,%d'", out.card, out.device), fmt.Sprintf("plughw:%d,%d", out.card, out.device)} {
		c := trace.Plain(ctx, "aplay", "-q", "-D", dev, "-")
		c.Stdin = bytes.NewReader(chime())
		b, err := c.CombinedOutput()
		if err == nil {
			return nil
		}
		said = b
	}
	if strings.Contains(string(said), "busy") {
		return errors.New("a VM uses the sound output of this client now")
	}
	return fmt.Errorf("the sound could not be played: %s", strings.TrimSpace(string(said)))
}

// chime makes a WAV file of two falling tones, twice.
func chime() []byte {
	const rate = 48000
	var pcm []byte
	for range 2 {
		for _, f := range []float64{880, 659.3} {
			for i := range rate * 6 / 10 {
				t := float64(i) / rate
				v := int16(math.Sin(2*math.Pi*f*t) * math.Exp(-4*t) * min(1, t*200) * 20000)
				pcm = binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16(pcm, uint16(v)), uint16(v))
			}
		}
	}
	h := []byte("RIFF")
	h = binary.LittleEndian.AppendUint32(h, uint32(36+len(pcm)))
	h = append(h, "WAVEfmt "...)
	h = binary.LittleEndian.AppendUint32(h, 16)
	h = binary.LittleEndian.AppendUint16(h, 1)
	h = binary.LittleEndian.AppendUint16(h, 2)
	h = binary.LittleEndian.AppendUint32(h, rate)
	h = binary.LittleEndian.AppendUint32(h, rate*4)
	h = binary.LittleEndian.AppendUint16(h, 4)
	h = binary.LittleEndian.AppendUint16(h, 16)
	h = append(h, "data"...)
	return append(binary.LittleEndian.AppendUint32(h, uint32(len(pcm))), pcm...)
}
