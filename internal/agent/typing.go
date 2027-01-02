package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var errStopped = errors.New("typing was stopped")

type typing struct {
	proto.Typing
	cancel context.CancelFunc
}

// beginTyping makes sure that only one thing is typed at a time. The returned
// function ends it.
func (v *vmManager) beginTyping(total int) (context.Context, func(), error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.input == nil {
		return nil, nil, errors.New("the VM is not running")
	}
	if v.st.State == proto.VMPaused {
		return nil, nil, errors.New("the VM is paused. Resume it first")
	}
	if v.typing != nil {
		return nil, nil, errors.New("something is being typed already")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &typing{Typing: proto.Typing{Total: total}, cancel: cancel}
	v.typing = t
	return ctx, func() {
		cancel()
		v.mu.Lock()
		if v.typing == t {
			v.typing = nil
		}
		v.mu.Unlock()
		v.notify()
	}, nil
}

func (v *vmManager) stopTyping() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.typing == nil {
		return errors.New("nothing is being typed")
	}
	v.typing.cancel()
	return nil
}

// typeText types in the background, like a person at the VM's keyboard.
func (v *vmManager) typeText(in *proto.TypeText) error {
	l := keyboard.Get(in.Layout)
	if l == nil {
		return fmt.Errorf("unknown keyboard layout %q", in.Layout)
	}
	if in.PerSec < 1 || in.PerSec > 100 {
		return errors.New("the typing speed must be from 1 to 100 characters per second")
	}
	text := []rune(keyboard.Clean(in.Text))
	if m := l.Missing(string(text)); len(m) > 0 {
		return fmt.Errorf("the layout %s can't type %s", l.Name, string(m))
	}
	ctx, end, err := v.beginTyping(len(text))
	if err != nil {
		return err
	}
	go func() {
		defer end()
		pause := time.Second / time.Duration(in.PerSec) / 2
		caps := []keyboard.Stroke{{Key: "CapsLock"}}
		if in.CapsLock { // off while typing, or upper and lower case would be swapped
			if v.press(ctx, caps, pause) != nil {
				return
			}
			defer v.press(context.Background(), caps, pause)
		}
		for i, r := range text {
			if v.press(ctx, l.Strokes(r), pause) != nil {
				return
			}
			v.typed(i + 1)
		}
	}()
	v.notify()
	return nil
}

// typed notes the progress for the web interface.
func (v *vmManager) typed(n int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.typing != nil {
		v.typing.Done = n
	}
}

// press presses keys one after another, each held for as long as the pause
// that follows it.
func (v *vmManager) press(ctx context.Context, strokes []keyboard.Stroke, pause time.Duration) error {
	for _, s := range strokes {
		var down, up []any
		add := func(on bool, key string) {
			if on {
				down = append(down, keyEvent(keyboard.Number(key), true))
				up = append([]any{keyEvent(keyboard.Number(key), false)}, up...)
			}
		}
		add(s.Shift, "ShiftLeft")
		add(s.AltGr, "AltRight")
		add(true, s.Key)
		for _, e := range [][]any{down, up} {
			if err := v.sendInput(e); err != nil {
				return err
			}
			time.Sleep(pause)
		}
		if ctx.Err() != nil {
			return errStopped
		}
	}
	return nil
}

func keyEvent(number int, down bool) any {
	return obj{"type": "key", "data": obj{"down": down, "key": obj{"type": "number", "data": number}}}
}

func (v *vmManager) sendInput(events []any) error {
	v.mu.Lock()
	q := v.input
	v.mu.Unlock()
	if q == nil {
		return errors.New("the VM is not running")
	}
	_, err := q.call(context.Background(), "input-send-event", obj{"events": events})
	return err
}
