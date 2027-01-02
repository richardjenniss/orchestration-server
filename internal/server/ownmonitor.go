package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/image/draw"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// What a client shows on its own monitor besides the VM. By default that is
// nothing, so that whoever sits there only ever sees the system in the VM.

// ownScreen is what the client gets.
func (s *State) ownScreen(c *Client) proto.OwnScreen {
	o := c.Own
	o.Picture = ""
	if len(s.StartPicture) > 0 && !o.ShowStart {
		h := sha256.Sum256(s.StartPicture)
		o.Picture = hex.EncodeToString(h[:8])
	}
	return o
}

// Text that iPXE writes while it loads our Linux is black on black. Should that
// fail, the colors come back first.
const (
	hideText = "set esc:hex 1b\necho ${esc:string}[30;40m${esc:string}[2J${esc:string}[H\n"
	showText = ":orch-trouble\necho ${esc:string}[0m${esc:string}[37;40m\necho The orchestration server's Linux could not be loaded. This computer needs the server to start.\nsleep 10\nexit 1\n"
)

// hiddenStart also keeps the kernel quiet. What it has to say is on the third
// terminal, so after Ctrl+Alt+F3.
var hiddenStart = []string{"loglevel=3", "systemd.show_status=false", "console=tty3", "vt.global_cursor_default=0", "orch.quiet=1"}

// linuxScript is the boot file for our Linux on this client.
func (c *Client) linuxScript(comment, ip, fingerprint, mode string, extra ...string) string {
	extra = append(c.staticArgs(), extra...)
	if c.Own.ShowStart || mode != proto.ModeHypervisor {
		return linuxScript(comment, ip, fingerprint, mode, c.Token, extra...)
	}
	var b strings.Builder
	for _, l := range strings.SplitAfter(linuxScript(comment, ip, fingerprint, mode, c.Token, append(extra, hiddenStart...)...), "\n") {
		switch word, _, _ := strings.Cut(strings.TrimSpace(l), " "); word {
		case "imgfree":
			b.WriteString(hideText)
		case "kernel", "initrd", "boot":
			l = strings.TrimSuffix(l, "\n") + " || goto orch-trouble\n"
		}
		b.WriteString(l)
	}
	return b.String() + showText
}

// vmScreen is the size of the VM's monitor in which a system with this UUID runs.
func (s *Server) vmScreen(id int, uuid string) string {
	c := s.store.Get().client(id)
	if c == nil || !usableUUID(strings.ToLower(uuid)) {
		return ""
	}
	if r := c.vmByUUID(uuid); r != nil {
		if x := s.hub.get(id).runs(r.ID); x != nil {
			return x.Best
		}
	}
	return ""
}

// turnedOff turns the client off after the system in its VM was shut down
// there, if that is wanted and nothing else needs the client.
func (s *Server) turnedOff(id int, vm string) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || !c.Own.PowerOff || c.Deploy.active() || c.copying() {
		return
	}
	// A root image is made from a VM that was shut down in just this way.
	making := func(v *ImageVersion) bool { return v.Client == id && (v.State == imageWaits || v.State == imageCopies) }
	if slices.ContainsFunc(st.Images, func(x *RootImage) bool { return slices.ContainsFunc(x.Versions, making) }) {
		return
	}
	ctx := by(s.ctx, "System in the VM")
	what := c.vmTask("Turn off client, because its VM was shut down", vm)
	if err := s.neededOn(id, c); err != nil {
		s.events.add(ctx, id, what, err)
		return
	}
	s.command(ctx, id, what, proto.CmdPowerOff, nil, 20*time.Second)
}

func (s *Server) neededOn(id int, c *Client) error {
	if s.held(id) || c.Waiting != nil {
		return errHeld
	}
	a := s.hub.get(id)
	if a == nil {
		return errors.New("the client is offline")
	}
	a.mu.Lock()
	running := a.status != nil && slices.ContainsFunc(a.status.Containers, func(x proto.CTStatus) bool { return x.State == proto.CTRunning })
	a.mu.Unlock()
	if running {
		return errors.New("containers are still running on this client")
	}
	return s.busy(id)
}

// ---- the picture ----

const (
	maxStartUpload = 20 << 20
	startW, startH = 1920, 1080
)

// startPicture makes what clients can show from what was uploaded.
func startPicture(b []byte) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, errors.New("this is no picture that the server can read. Use PNG, JPEG or GIF")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width*cfg.Height > 50_000_000 {
		return nil, fmt.Errorf("the picture has %d x %d dots, which is too much", cfg.Width, cfg.Height)
	}
	p, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("the picture is damaged: %w", err)
	}
	w, h := p.Bounds().Dx(), p.Bounds().Dy()
	if w > startW || h > startH {
		if w*startH > h*startW {
			w, h = startW, max(1, h*startW/w)
		} else {
			w, h = max(1, w*startH/h), startH
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Rect, image.Black, image.Point{}, draw.Src) // behind what is transparent
	draw.CatmullRom.Scale(out, out.Rect, p, p.Bounds(), draw.Over, nil)
	var buf bytes.Buffer
	err = jpeg.Encode(&buf, out, &jpeg.Options{Quality: 85})
	return buf.Bytes(), err
}

func (s *Server) serveStartPicture(w http.ResponseWriter, r *http.Request) {
	t, st := bearer(r), s.store.Get()
	if !tokenRE.MatchString(t) || !slices.ContainsFunc(st.Clients, func(c *Client) bool { return c.Token == t }) {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	sendStartPicture(w, r, st)
}

func sendStartPicture(w http.ResponseWriter, r *http.Request, st *State) {
	if len(st.StartPicture) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(st.StartPicture)
}

// tellOwn sends changed settings to one client or, with 0, to all.
func (s *Server) tellOwn(r *http.Request, id int) error {
	if id != 0 {
		return s.sendConsole(r.Context(), id)
	}
	for _, c := range s.store.Get().Clients {
		go s.sendConsole(apart(r.Context()), c.ID)
	}
	return nil
}

func (s *Server) ownMonitorRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}

	mux.HandleFunc("PUT /api/clients/{id}/own", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in proto.OwnScreen
		if !found || !readJSON(w, r, &in) {
			return
		}
		if !proto.ValidMonitor(in.Size) {
			httpError(w, http.StatusBadRequest, errors.New("unknown size of a monitor"))
			return
		}
		in.Picture = ""
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			c.Own = in
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), id, "Settings of the client's own monitor changed", nil)
		if err := s.tellOwn(r, id); err != nil {
			httpError(w, http.StatusConflict, fmt.Errorf("the settings are saved, but the client could not apply them: %w", err))
			return
		}
		writeJSON(w, ok)
	})

	mux.HandleFunc("GET /api/start-picture", func(w http.ResponseWriter, r *http.Request) { sendStartPicture(w, r, s.store.Get()) })
	set := func(w http.ResponseWriter, r *http.Request, p []byte, what string) {
		if s.save(w, func(st *State) error { st.StartPicture = p; return nil }) {
			s.events.add(r.Context(), 0, what, nil)
			s.tellOwn(r, 0)
			writeJSON(w, ok)
		}
	}
	mux.HandleFunc("PUT /api/start-picture", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxStartUpload))
		if err != nil {
			httpError(w, http.StatusBadRequest, errors.New("the file is larger than 20 MB"))
			return
		}
		p, err := startPicture(b)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		set(w, r, p, "Start picture of the clients changed")
	})
	mux.HandleFunc("DELETE /api/start-picture", func(w http.ResponseWriter, r *http.Request) { set(w, r, nil, "Start picture of the clients removed") })
}
