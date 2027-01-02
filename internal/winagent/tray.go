package winagent

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/diag"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The icon in the notification area belongs to a copy of this program that runs
// as the person who is signed in. It talks to the service in lines of JSON. The
// service tells it about the connection to the server, and reads the
// diagnostics for administrators. For other people the copy reads them itself,
// so they see no more than their own account may.

const (
	trayArg  = "tray"
	trayName = "Orchestration Agent"
)

// trayInfo is what the window About shows.
type trayInfo struct {
	Version       string `json:"version"`
	Server        string `json:"server"`
	ServerVersion string `json:"serverVersion,omitempty"`
	Client        int    `json:"client,omitempty"`
	Name          string `json:"name,omitempty"`
	Connected     bool   `json:"connected"`
}

// trayMsg goes both ways.
type trayMsg struct {
	Info     *trayInfo `json:"info,omitempty"`
	Diagnose bool      `json:"diagnose,omitempty"` // a question, or its answer
	Text     string    `json:"text,omitempty"`
	Own      bool      `json:"own,omitempty"` // this person is no administrator, so the copy reads it itself
	Err      string    `json:"err,omitempty"`
}

func (i *trayInfo) state() string {
	if i.Connected {
		return "Connected to the server"
	}
	return "Not connected to the server"
}

// about is the text of the window About.
func (i *trayInfo) about() string {
	var b strings.Builder
	line := func(k, v string) { fmt.Fprintf(&b, "%s: %s\n", k, cmp.Or(v, "unknown")) }
	fmt.Fprintf(&b, "%s %s\n\n", trayName, i.Version)
	host, _ := os.Hostname()
	line("This computer", host)
	if i.Client != 0 {
		line("Client", fmt.Sprintf("%d (%s)", i.Client, i.Name))
	}
	line("Server", i.Server)
	if i.ServerVersion != "" {
		line("Version of the server", i.ServerVersion)
	}
	b.WriteString(i.state())
	return b.String()
}

// ---- the service's side ----

// desk is what the service knows for the icons.
type desk struct {
	mu   sync.Mutex
	info trayInfo
	busy sync.Mutex // one diagnosis at a time
}

func (d *desk) set(w *proto.WinWelcome, server string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.info = trayInfo{Server: server, ServerVersion: w.Version, Client: w.ClientID, Name: w.Name, Connected: true}
}

func (d *desk) lost() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.info.Connected = false
}

func (d *desk) get(server string) trayInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	i := d.info
	i.Version, i.Server = Version, cmp.Or(i.Server, server)
	return i
}

// serveTray answers one icon until it ends. The caller closes the connection.
func (a *Agent) serveTray(ctx context.Context, c io.ReadWriter, admin bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	send := func(m trayMsg) error {
		b, _ := json.Marshal(m)
		mu.Lock()
		defer mu.Unlock()
		_, err := c.Write(append(b, '\n'))
		return err
	}
	first := a.cfg.Server
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for last := (trayInfo{}); ; {
			if i := a.desk.get(first); i != last {
				if last = i; send(trayMsg{Info: &i}) != nil {
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	r := bufio.NewReader(c)
	for {
		b, err := readLine(r, 4<<10)
		if err != nil {
			return
		}
		var m trayMsg
		if json.Unmarshal(b, &m) != nil || !m.Diagnose {
			continue
		}
		if !admin {
			send(trayMsg{Diagnose: true, Own: true})
			continue
		}
		go func() {
			out := trayMsg{Diagnose: true}
			if !a.desk.busy.TryLock() {
				out.Err = "the diagnostics are being read already. Try again in a minute"
			} else {
				defer a.desk.busy.Unlock()
				dctx, dc := context.WithTimeout(ctx, diag.Limit+10*time.Second)
				defer dc()
				l, err := a.diagnose(dctx)
				if err != nil {
					out.Err = err.Error()
				} else {
					out.Text = diagText(a.desk.get(first), l, "")
				}
			}
			send(out)
		}()
	}
}

// diagText is for somebody at the PC. What the server hands out goes through
// more filters, because it knows the names, keys and serial numbers.
func diagText(i trayInfo, l []diag.Section, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s, diagnostics from %s\nPasswords are left out, and serial numbers where they can be recognized. Names and addresses are not.\n%s", trayName, Version, time.Now().Format("2006-01-02 15:04:05 MST"), note)
	fmt.Fprintf(&b, "\n== About ==\n%s\n", i.about())
	for _, x := range l {
		fmt.Fprintf(&b, "\n== %s ==\n%s\n", x.Name, x.Text)
	}
	return diag.HideSerials(trace.Mask(b.String(), nil), nil)
}

func diagFile() string { return "diagnostics-" + time.Now().Format("2006-01-02-15-04") + ".txt" }

// ---- the icon's side ----

// trayLink is the icon's connection to the service.
type trayLink struct {
	changed func() // after new information

	mu    sync.Mutex
	w     io.Writer
	info  trayInfo
	reply chan trayMsg
}

func (t *trayLink) get() trayInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	i := t.info
	i.Version = cmp.Or(i.Version, Version)
	return i
}

// follow reads from the service until the connection ends.
func (t *trayLink) follow(c io.ReadWriter) error {
	t.mu.Lock()
	t.w = c
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.w, t.info.Connected = nil, false
		if t.reply != nil {
			t.reply <- trayMsg{Err: "the agent has ended. Try again in a minute"}
			t.reply = nil
		}
		t.mu.Unlock()
		t.changed()
	}()
	r := bufio.NewReader(c)
	for {
		b, err := readLine(r, 16<<20)
		if err != nil {
			return err
		}
		var m trayMsg
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		t.mu.Lock()
		if m.Info != nil {
			t.info = *m.Info
		}
		if m.Diagnose && t.reply != nil {
			t.reply <- m
			t.reply = nil
		}
		t.mu.Unlock()
		if m.Info != nil {
			t.changed()
		}
	}
}

// diagnose asks the service. Without it, or without its rights, the program
// reads what it can itself.
func (t *trayLink) diagnose() (string, error) {
	ch := make(chan trayMsg, 1)
	t.mu.Lock()
	w := t.w
	if t.reply != nil {
		t.mu.Unlock()
		return "", errors.New("the diagnostics are being read already")
	}
	if w != nil {
		t.reply = ch
	}
	t.mu.Unlock()
	if w == nil {
		return t.own("The agent's service does not answer, so this was read without its rights.\n")
	}
	if _, err := io.WriteString(w, `{"diagnose":true}`+"\n"); err != nil {
		t.mu.Lock()
		t.reply = nil
		t.mu.Unlock()
		return t.own("The agent's service does not answer, so this was read without its rights.\n")
	}
	select {
	case m := <-ch:
		if m.Own {
			return t.own("Read with the rights of an account that is no administrator, so parts are missing.\n")
		}
		if m.Err != "" {
			return "", errors.New(m.Err)
		}
		return m.Text, nil
	case <-time.After(diag.Limit + 20*time.Second):
		t.mu.Lock()
		t.reply = nil
		t.mu.Unlock()
		return "", errors.New("the agent did not answer in time")
	}
}

func (t *trayLink) own(note string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), diag.Limit+10*time.Second)
	defer cancel()
	l, err := ownDiagnosis(ctx)
	if err != nil {
		return "", err
	}
	return diagText(t.get(), l, note), nil
}

// diagHint tells where else the text can be had.
var diagHint = "The administrator can also read this from the server, with the button Diagnostics on the page of this " + map[bool]string{true: "Windows", false: "Linux"}[runtime.GOOS == "windows"] + "."
