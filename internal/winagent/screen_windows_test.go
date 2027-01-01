package winagent

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == screenArg { // the copy that TestScreenHelper starts
		if showScreen() != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestScreenHelper(t *testing.T) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ALL_ACCESS, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	var h screenHelper
	look := func(width int) int {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		h.mu.Lock()
		defer h.mu.Unlock()
		p, err := h.ask(ctx, token, 1, width)
		if err != nil {
			t.Fatal(err)
		}
		c, err := jpeg.DecodeConfig(bytes.NewReader(p.JPEG))
		if err != nil {
			t.Skip("no picture: ", p.Note)
		}
		return c.Width
	}
	if w := look(480); w != 480 {
		t.Error("width", w)
	}
	first := h.proc
	if w := look(200); w != 200 || h.proc != first {
		t.Error("width", w, "or another program")
	}
	windows.TerminateProcess(h.proc, 1)
	windows.WaitForSingleObject(h.proc, 5000)
	ctx := context.Background()
	if _, err := h.ask(ctx, token, 1, 200); err == nil {
		t.Error("an ended program answered")
	}
	h.stop()
	look(200)
	h.stop()
}

func TestNICs(t *testing.T) {
	w := &windowsPC{}
	w.nics()
	t.Logf("%+v", w.nics())
}
