package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersonalize(t *testing.T) {
	root := t.TempDir()
	put := func(p, text string) {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(text), 0o644)
	}
	put("WINDOWS/panther/Unattend.xml", "old")
	put("ProgramData/Orchestration Agent/config.json", `{"server":"10.0.0.1","enrollKey":"k","token":"abc"}`)
	if err := personalize(root, []byte("new")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"WINDOWS/panther/Unattend.xml", "WINDOWS/panther/Unattend/unattend.xml"} {
		if b, err := os.ReadFile(filepath.Join(root, p)); err != nil || string(b) != "new" {
			t.Error(p, string(b), err)
		}
	}
	if l, _ := os.ReadDir(filepath.Join(root, "WINDOWS/panther")); len(l) != 2 {
		t.Error("a second answer file besides the old one: ", l)
	}
	b, _ := os.ReadFile(filepath.Join(root, "ProgramData/Orchestration Agent/config.json"))
	if s := string(b); strings.Contains(s, "token") || !strings.Contains(s, `"enrollKey":"k"`) {
		t.Error(s)
	}
	put("Windows2/x", "")
	if personalize(filepath.Join(root, "Windows2"), nil) == nil {
		t.Error("no Windows, but no error")
	}
}
