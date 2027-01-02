package diag

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	l := Parse("noise before\n\n@@ first 2 Memory\r\na\r\n\r\n\r\n\r\nb\r\nc\n@@ last 1 Errors of today\nold\nnew\n@@ first 0 Long\nx\n@@ nothing\n")
	if len(l) != 3 || l[0].Name != "Memory" || l[0].Text != "a\n\nb\nc" || l[1].Name != "Errors of today" || l[2].Text != "x\n@@ nothing" {
		t.Fatalf("%+v", l)
	}
	if s, ok := l[0].Short(); !ok || s != "a\nb\n(1 more lines in the full version)" {
		t.Errorf("first lines: %q", s)
	}
	if s, _ := l[1].Short(); s != "(1 more lines in the full version)\nnew" {
		t.Errorf("last lines: %q", s)
	}
	if _, ok := l[2].Short(); ok {
		t.Error("the short version has a section that it should not")
	}
	s := Section{Text: strings.Repeat("ä", 500), Keep: KeepFirst, Lines: 1}
	if x, _ := s.Short(); len([]rune(x)) != maxLine+3 {
		t.Errorf("a long line has %d characters", len([]rune(x)))
	}
	if x := Parse("@@ first 1 A\n" + strings.Repeat("0123456789\n", 20000)); len(x[0].Text) > maxText+50 {
		t.Error("a long section was not cut")
	}
}

// The script must work on whatever machine the tests run.
func TestLinux(t *testing.T) {
	l, err := Linux(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, s := range l {
		m[s.Name] = s.Text
	}
	if !strings.Contains(m["System"], "kernel") || !strings.Contains(m["Memory"], "MemTotal:") || !strings.Contains(m["Memory by program"], "diag.test") {
		t.Errorf("sections are missing: %v", m)
	}
}

func TestScripts(t *testing.T) {
	for n, s := range map[string]string{"linux": LinuxScript, "windows": WindowsScript} {
		if i := strings.IndexFunc(s, func(r rune) bool { return r > 126 || r == '\r' }); i >= 0 {
			t.Errorf("%s has a character that is not ASCII at %d", n, i)
		}
	}
}
