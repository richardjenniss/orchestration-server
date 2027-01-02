// orch-signin runs in containers of the server, next to programs that can't ask an
// LDAP server by themselves, such as Node-RED and Home Assistant.
//
//	orch-signin CONFIG check      name and password come as JSON over the input
//	orch-signin CONFIG find NAME  somebody who signed in before
//	orch-signin CONFIG list       everybody who may use the program
//	orch-signin CONFIG home       for Home Assistant: both come in the environment
//
// It ends with 1 when the answer is no, and with 2 when the directory is down.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/signin"
)

// groups are those of Home Assistant.
var groups = map[string]string{"Read only": "system-read-only", "User": "system-users", "Administrator": "system-admin"}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, signin.ErrRefused) {
			os.Exit(1)
		}
		os.Exit(2)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: orch-signin CONFIG check|find|list|home")
	}
	c, err := signin.Load(args[0])
	if err != nil {
		return err
	}
	out := json.NewEncoder(os.Stdout)
	switch {
	case args[1] == "check":
		var in struct{ User, Password string }
		if err := json.NewDecoder(io.LimitReader(os.Stdin, 64<<10)).Decode(&in); err != nil {
			return err
		}
		p, err := c.Check(in.User, in.Password)
		if err != nil {
			return err
		}
		return out.Encode(p)
	case args[1] == "find" && len(args) == 3:
		p, err := c.Find(args[2])
		if err != nil {
			return err
		}
		return out.Encode(p)
	case args[1] == "list":
		l, err := c.List()
		if err != nil {
			return err
		}
		return out.Encode(l)
	case args[1] == "home":
		user := os.Getenv("username")
		p, err := c.Check(user, os.Getenv("password"))
		if err != nil {
			return err
		}
		if p.User != user { // it would be an account of its own there
			return signin.ErrRefused
		}
		_, err = fmt.Printf("name = %s\ngroup = %s\n", strings.Map(func(r rune) rune {
			if r < ' ' {
				return ' '
			}
			return r
		}, p.Name), groups[p.Profile])
		return err
	}
	return errors.New("unknown command")
}
