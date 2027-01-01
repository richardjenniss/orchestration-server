package server

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The web interface on the server's own screen: a browser without a desktop
// (orch-gui.service) that shows nothing else. It signs in like any other.

const (
	guiUnit    = "orch-gui.service"
	guiStarted = "/run/orch-gui-started"
)

// fromServer tells whether a request comes from that browser.
func fromServer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

// viewOnlyPaths are what a screen that nobody uses may go on to read, when it
// shows the clients' screens or the network map. A path that ends with a slash
// stands for everything below it.
var viewOnlyPaths = []string{"/api/state", "/api/session", "/api/logout", "/api/screens/", "/api/network/map", "/api/network/history"}

func viewOnly(r *http.Request) bool {
	if r.Method != http.MethodGet && r.URL.Path != "/api/logout" {
		return false
	}
	for _, p := range viewOnlyPaths {
		if r.URL.Path == p || strings.HasSuffix(p, "/") && strings.HasPrefix(r.URL.Path, p) {
			return true
		}
	}
	return false
}

func (s *Server) screenRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/session/view-only", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(sessionCookie); err == nil {
			s.auth.mu.Lock()
			if _, known := s.auth.m[c.Value]; known {
				s.auth.view[c.Value] = true
			}
			s.auth.mu.Unlock()
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/server/screen", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			StartGUI bool `json:"startGui"`
		}
		if readJSON(w, r, &in) && s.save(w, func(st *State) error { st.StartGUI = in.StartGUI; return nil }) {
			writeJSON(w, ok)
		}
	})
}

// closeScreen goes back to the text menu. It needs no password, because
// whoever is at the server can get there with Ctrl+Alt+F1 too.
func (s *Server) closeScreen(w http.ResponseWriter, r *http.Request) {
	if !fromServer(r) {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
	go func() {
		time.Sleep(200 * time.Millisecond)
		s.sys.run("systemctl", "--no-block", "stop", guiUnit)
	}()
}

// ---- in the console dialog ----

// firstTime is true once after each start of the machine.
func firstTime(mark string) bool {
	if _, err := os.Stat(mark); err == nil {
		return false
	}
	return os.WriteFile(mark, nil, 0o644) == nil
}

// openGUI shows the browser and returns when it is closed, which Ctrl+Alt+F1
// does too: that switches to this dialog's own console.
func openGUI() {
	os.WriteFile(guiStarted, nil, 0o644)
	began := time.Now()
	err := exec.Command("systemctl", "start", guiUnit).Run()
	for err == nil && exec.Command("systemctl", "is-active", "--quiet", guiUnit).Run() == nil {
		if sysfs("/sys/class/tty/tty0/active") == "tty1" {
			exec.Command("systemctl", "stop", guiUnit).Run()
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil || time.Since(began) < 8*time.Second {
		say("The web interface can't be shown on this screen. This machine's graphics may not be supported, or it has too little memory.\n\nUse the web interface from another computer.")
	}
}
