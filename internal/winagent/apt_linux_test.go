package winagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAptOutput(t *testing.T) {
	for l, want := range map[string]string{
		"Inst libc6 [2.41-12] (2.41-12+deb13u1 Debian:13.2/stable [amd64]) []":                   "libc6: From 2.41-12 to 2.41-12+deb13u1",
		"Inst linux-image-7.3.8+deb13-amd64 (7.3.8-1~bpo13+1 Debian Backports:stable-backports)": "linux-image-7.3.8+deb13-amd64: New, version 7.3.8-1~bpo13+1",
		"Conf libc6 (2.41-12+deb13u1 Debian:13.2/stable [amd64])":                                "",
		"Calculating upgrade...": "",
	} {
		got := ""
		if x := aptPlan(l); x != nil {
			got = x.ID + ": " + x.Detail
		}
		if got != want {
			t.Errorf("%s: %q", l, got)
		}
	}
	read := func(err error, lines ...string) error {
		var a aptSources
		for _, l := range lines {
			a.line(l)
		}
		return a.err(err)
	}
	failed := errors.New("exit code 100")
	hit, disc, gone := "Hit:2 http://deb.debian.org/debian trixie InRelease", "Ign:1 cdrom://[Debian] trixie InRelease", "W: Failed to fetch http://deb.debian.org/debian/dists/trixie/InRelease  Could not resolve 'deb.debian.org'"
	if read(nil, disc, hit) != nil || read(failed, hit, gone) == nil || read(nil, disc) == nil {
		t.Error("wrong answer about the sources")
	}
	if err := read(nil, gone); err == nil || !strings.Contains(err.Error(), "Could not resolve") {
		t.Error(err)
	}
	if got := lastLine("Reading...\nE: Sub-process failed\nN: note"); got != "Sub-process failed" {
		t.Error(got)
	}
	if m := aptProgressRE.FindStringSubmatch("pmstatus:libc6:amd64:40.1234:Installing"); m == nil {
		t.Error("no progress with an architecture in the name")
	} else if m[2] != "40.1234" {
		t.Error(m)
	}
}

func TestNewKernel(t *testing.T) {
	dir, start := t.TempDir(), time.Now().Add(-time.Hour)
	file := func(name string, at time.Time) {
		p := filepath.Join(dir, name)
		os.WriteFile(p, nil, 0o644)
		os.Chtimes(p, at, at)
	}
	for _, f := range []string{"initrd.img-7.1", "vmlinuz-7.1", "initrd.img-7.0", "vmlinuz-7.0"} {
		file(f, start.Add(-time.Hour))
	}
	file("initrd.img-7.1", time.Now()) // made anew for the running one
	if newKernel(dir, "7.1", start) {
		t.Error("no new kernel, but a restart")
	}
	file("initrd.img-7.2", time.Now())
	file("vmlinuz-7.2", start.Add(-9*time.Hour))
	if !newKernel(dir, "7.1", start) {
		t.Error("the new kernel was missed")
	}
}

// The scripts of packages print too. apt closes its progress channel for them,
// so it must not be the one for the output.
func TestAptProgress(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "apt-get"), []byte(`#!/bin/sh
for a; do case "$a" in APT::Status-Fd=*) fd=${a#*=};; esac; done
eval "echo pmstatus:linux:50.0:Half >&$fd"
eval "exec $fd>&-"
echo printed by a script
`), 0o755)
	old := aptEnv
	defer func() { aptEnv = old }()
	aptEnv = append(append([]string{}, old...), "PATH="+dir+":/usr/bin:/bin")
	var got []string
	if err := (&linuxPC{}).aptProgress(t.Context(), func(l string) { got = append(got, l) }, "upgrade"); err != nil {
		t.Fatal(err, got)
	}
	if strings.Join(got, "|") != "pmstatus:linux:50.0:Half|printed by a script" {
		t.Error(got)
	}
}
