package winagent

import "testing"

func TestOpenFolder(t *testing.T) {
	l := []shellWindow{{1, "Downloads", `C:\Users\r\Downloads`}, {2, "This PC", "::{20D04FE0-3AEA-1069-A2D8-08002B30309D}"}, {3, "Docs", `C:\Docs`}, {3, "Tools", `D:\Tools`}, {4, "Same", `C:\a\Same`}, {4, "Same", `C:\b\Same`}, {5, "System (C:)", `C:\`}, {6, "share", `\\nas\share`}}
	for _, x := range []struct {
		hwnd        int64
		title, path string
	}{{1, "Downloads - File Explorer", `C:\Users\r\Downloads`}, {2, "This PC", ""}, {3, "Tools and 1 more tab - File Explorer", `D:\Tools`}, {3, "Something else", ""}, {4, "Same and 1 more tab", ""}, {5, "x", `C:\`}, {6, "share", `\\nas\share`}, {7, "x", ""}} {
		p := openFolder(l, x.hwnd, x.title)
		if got := ""; p != nil {
			if got = p.Path; got != x.path || p.Name == "" {
				t.Errorf("%+v: %+v", x, p)
			}
		} else if x.path != "" {
			t.Errorf("%+v: nothing", x)
		}
	}
}
