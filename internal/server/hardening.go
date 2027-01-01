package server

import (
	"embed"
	"strings"
)

// The lists are our own wording of settings that the CIS Benchmark for
// stand-alone Windows 11 recommends at level 1. See docs/DESIGN.md.
//
//go:embed data/harden.ps1 data/harden-main.txt data/harden-signin.txt
var hardenFiles embed.FS

// BuiltinCommand is a saved command that comes with the server.
type BuiltinCommand struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Note  string `json:"note"`
	Check bool   `json:"check"` // it can also only check
	set   string // main or signin
	mode  string // apply or undo
}

var builtins = []BuiltinCommand{
	{ID: "harden", Name: "Harden Windows", Check: true, set: "main", mode: "apply",
		Note: "Sets up a stand-alone PC along the lines of CIS Level 1. Leaves out Secure Boot, BitLocker, TPM and the sign-in rules."},
	{ID: "harden-undo", Name: "Undo hardening", set: "main", mode: "undo",
		Note: "Puts the settings from before \"Harden Windows\" back."},
	{ID: "harden-signin", Name: "Harden the sign-in rules", Check: true, set: "signin", mode: "apply",
		Note: "Passwords of 14 characters, a lockout after 5 wrong ones, and a screen lock after 15 minutes."},
	{ID: "harden-signin-undo", Name: "Undo sign-in hardening", set: "signin", mode: "undo",
		Note: "Puts the settings from before \"Harden the sign-in rules\" back."},
}

func builtin(id string) *BuiltinCommand {
	for i := range builtins {
		if builtins[i].ID == id {
			return &builtins[i]
		}
	}
	return nil
}

// builtinScript puts the PowerShell of a command together, or returns "" if
// there is no such command.
func builtinScript(id string, checkOnly bool) string {
	if id == virtioJob {
		return virtioScript
	}
	b := builtin(id)
	if b == nil {
		return defenderBuiltin(id)
	}
	mode, table := b.mode, ""
	if checkOnly && b.Check {
		mode = "check"
	}
	if mode != "undo" {
		t, _ := hardenFiles.ReadFile("data/harden-" + b.set + ".txt")
		table = strings.TrimSpace(string(t))
	}
	engine, _ := hardenFiles.ReadFile("data/harden.ps1")
	return "$Mode = '" + mode + "'\n$Set = '" + b.set + "'\n$Table = @'\n" + table + "\n'@\n" + string(engine)
}
