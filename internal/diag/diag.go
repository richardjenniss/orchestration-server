// Package diag collects what helps to find a fault on a machine, as text that
// people can read and pass on. The scripts print sections. They leave out
// passwords, keys, serial numbers and the arguments of programs.
package diag

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// LinuxScript is for bash, as root.
	//go:embed linux.sh
	LinuxScript string
	// WindowsScript is for Windows PowerShell, as administrator. It has only
	// ASCII characters, so that it works however it was loaded.
	//go:embed windows.ps1
	WindowsScript string
)

// Which lines of a section the short version has.
const (
	KeepFirst = "first"
	KeepLast  = "last"
)

// Section is a part of the text.
type Section struct {
	Name  string `json:"name"`
	Text  string `json:"text"`
	Keep  string `json:"keep,omitempty"`
	Lines int    `json:"lines,omitempty"` // in the short version. 0 leaves the section out
}

const (
	maxText = 64 << 10 // of a section
	maxLine = 160      // in the short version
)

// Limit is how long a machine may take.
const Limit = 75 * time.Second

var headRE = regexp.MustCompile(`^@@ (first|last) (\d+) (.+?)\s*$`)

// Parse splits what a script printed.
func Parse(out string) []Section {
	var l []Section
	var b strings.Builder
	end := func() {
		if len(l) > 0 {
			l[len(l)-1].Text = tidy(b.String())
		}
		b.Reset()
	}
	for line := range strings.Lines(strings.ToValidUTF8(out, "?")) {
		line = strings.TrimRight(line, " \t\r\n")
		if m := headRE.FindStringSubmatch(line); m != nil {
			end()
			n, _ := strconv.Atoi(m[2])
			l = append(l, Section{Name: m[3], Keep: m[1], Lines: n})
			continue
		}
		b.WriteString(line + "\n")
	}
	end()
	return l
}

var gapRE = regexp.MustCompile(`\n{3,}`)

func tidy(s string) string {
	s = strings.Trim(gapRE.ReplaceAllString(s, "\n\n"), "\n")
	if len(s) > maxText {
		s = strings.ToValidUTF8(s[:maxText], "") + "\n(cut off here)"
	}
	return s
}

// Short is the text of the short version, and whether it has this section at all.
func (s *Section) Short() (string, bool) {
	if s.Lines == 0 {
		return "", false
	}
	var l []string
	for _, x := range strings.Split(s.Text, "\n") {
		if strings.TrimSpace(x) == "" {
			continue
		}
		if r := []rune(x); len(r) > maxLine {
			x = string(r[:maxLine]) + "..."
		}
		l = append(l, x)
	}
	if n := len(l) - s.Lines; n > 0 {
		note := "(" + strconv.Itoa(n) + " more lines in the full version)"
		if s.Keep == KeepLast {
			l = append([]string{note}, l[n:]...)
		} else {
			l = append(l[:s.Lines:s.Lines], note)
		}
	}
	return strings.Join(l, "\n"), true
}

// Linux runs the script on this machine.
func Linux(ctx context.Context) ([]Section, error) {
	ctx, cancel := context.WithTimeout(ctx, Limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-s")
	cmd.Stdin = strings.NewReader(LinuxScript)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C.UTF-8", "SYSTEMD_COLORS=0")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	l := Parse(out.String())
	if len(l) == 0 {
		if err == nil {
			err = errors.New("the script printed nothing")
		}
		return nil, err
	}
	if ctx.Err() != nil {
		l = append(l, Section{Name: "Not complete", Text: "Reading the rest took too long.", Keep: KeepFirst, Lines: 1})
	}
	return l, nil
}
