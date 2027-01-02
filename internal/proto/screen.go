package proto

import (
	"fmt"
	"slices"
)

// ScreenSizes are the fixed sizes that a VM's screen can have.
var ScreenSizes = []string{"640x480", "800x600", "1024x768", "1280x720", "1280x768", "1280x800", "1280x1024",
	"1366x768", "1440x900", "1400x1050", "1680x1050", "1920x1080", "1920x1200", "2560x1080", "2560x1440", "3440x1440", "3840x2160"}

// Sizes that follow the client's monitor.
const (
	ScreenAuto = "auto" // a 4K monitor counts as 1920x1080, and the picture is scaled up
	ScreenFull = "full" // every point of the monitor, also with 4K
)

// DefaultScreen is used when nothing is known about the monitor.
const DefaultScreen = "1280x1024"

// Monitor is a screen that is connected to a client.
type Monitor struct {
	Port   string `json:"port"` // such as DP-1, empty when only the picture of the firmware is known
	Name   string `json:"name"` // such as DELL U2419H
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Inches int    `json:"inches,omitempty"` // its diagonal
}

func (m *Monitor) Size() string { return fmt.Sprintf("%dx%d", m.Width, m.Height) }

// ValidScreen tells whether a VM or a desktop can be set to s.
func ValidScreen(s string) bool {
	return s == ScreenAuto || s == ScreenFull || slices.Contains(ScreenSizes, s)
}

// ValidMonitor tells whether s can be the size of a client's monitor.
func ValidMonitor(s string) bool { return s == "" || slices.Contains(ScreenSizes, s) }

// The largest picture that QEMU's VNC server can show.
const (
	maxScreenW = 5120
	maxScreenH = 2160
)

// ScreenSize returns the points that a setting means on a monitor of the given
// size, such as "1920x1080". An unknown monitor counts as the default size.
func ScreenSize(setting, monitor string) (w, h int) {
	if !ValidScreen(setting) {
		setting = DefaultScreen
	}
	if setting != ScreenAuto && setting != ScreenFull {
		fmt.Sscanf(setting, "%dx%d", &w, &h)
		return w, h
	}
	if n, _ := fmt.Sscanf(monitor, "%dx%d", &w, &h); n != 2 || w < 640 || h < 480 {
		fmt.Sscanf(DefaultScreen, "%dx%d", &w, &h)
		return w, h
	}
	// A whole fraction of the monitor's size stays sharp when it is scaled up.
	for n := 1; ; n++ {
		x, y := w/n, h/n
		if x <= maxScreenW && y <= maxScreenH && (setting == ScreenFull || min(x, y) < 2160) {
			return x, y
		}
	}
}
