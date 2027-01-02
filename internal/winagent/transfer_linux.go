package winagent

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/richardjenniss/orchestration-server/internal/files"
)

// whose finds the person for files: who is at the screen, else who is signed
// in, else the first account of a person, else root.
func whose() (*user.User, error) {
	for _, l := range strings.Split(readTrim("/run/systemd/seats/seat0"), "\n") {
		if id, ok := strings.CutPrefix(l, "ACTIVE_UID="); ok {
			if n, _ := strconv.Atoi(id); n >= 1000 && n < 60000 {
				if u, err := user.LookupId(id); err == nil {
					return u, nil
				}
			}
		}
	}
	for _, name := range loggedIn("/proc") {
		if u, err := user.Lookup(name); err == nil {
			return u, nil
		}
	}
	best := 60000
	for _, l := range strings.Split(readTrim("/etc/passwd"), "\n") {
		if f := strings.Split(l, ":"); len(f) > 6 {
			if n, err := strconv.Atoi(f[2]); err == nil && n >= 1000 && n < best {
				if i, err := os.Stat(f[5]); err == nil && i.IsDir() {
					best = n
				}
			}
		}
	}
	if best < 60000 {
		return user.LookupId(strconv.Itoa(best))
	}
	return user.LookupId("0")
}

type child struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out io.ReadCloser
}

func (c *child) Read(b []byte) (int, error)  { return c.out.Read(b) }
func (c *child) Write(b []byte) (int, error) { return c.in.Write(b) }
func (c *child) Close() error {
	c.in.Close()
	c.out.Close()
	go c.cmd.Wait() // it ends with its input
	return nil
}

func (l *linuxPC) files() (io.ReadWriteCloser, error) {
	u, err := whose()
	if err != nil {
		return nil, err
	}
	groups, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/proc/self/exe", filesArg, u.Uid, u.Gid, strings.Join(groups, ","), u.Username, u.HomeDir)
	cmd.Env, cmd.Dir, cmd.Stderr = []string{"HOME=" + u.HomeDir, "PATH=/usr/bin:/bin"}, "/", os.Stderr
	c := &child{cmd: cmd}
	if c.in, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if c.out, err = cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	return c, cmd.Start()
}

// serveFiles is the whole work of the copy. It gives up the rights of root
// before it looks at the request.
func serveFiles(args []string) error {
	if len(args) != 5 {
		return errors.New("this is for the agent itself")
	}
	uid, err1 := strconv.Atoi(args[0])
	gid, err2 := strconv.Atoi(args[1])
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	var groups []int
	for _, g := range strings.Split(args[2], ",") {
		if n, err := strconv.Atoi(g); err == nil {
			groups = append(groups, n)
		}
	}
	if err := errors.Join(syscall.Setgroups(groups), syscall.Setgid(gid), syscall.Setuid(uid)); err != nil {
		return err
	}
	syscall.Umask(0o022)
	name, home := args[3], args[4]
	s := &files.System{
		Open: func(dir string) (*os.Root, error) { return os.OpenRoot(filepath.Clean("/" + dir)) },
		Free: func(dir string) int64 {
			var f syscall.Statfs_t
			if syscall.Statfs(dir, &f) != nil {
				return 0
			}
			return int64(f.Bavail) * f.Bsize
		},
		Places: func(a *files.Answer) error {
			a.User, a.Places = name, userPlaces(home)
			return nil
		},
	}
	return s.Serve(stdio{os.Stdin, os.Stdout})
}

// userPlaces starts with the home folder. The names of the others depend on the language.
func userPlaces(home string) []files.Place {
	l := []files.Place{{Name: "Home folder", Path: home}}
	dirs := readTrim(filepath.Join(home, ".config/user-dirs.dirs"))
	for _, k := range [][2]string{{"DESKTOP", "Desktop"}, {"DOWNLOAD", "Downloads"}, {"DOCUMENTS", "Documents"}} {
		p := filepath.Join(home, k[1])
		for _, x := range strings.Split(dirs, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(x), "XDG_"+k[0]+"_DIR="); ok {
				p = strings.Replace(strings.Trim(v, `"`), "$HOME", home, 1)
			}
		}
		p = filepath.Clean(p)
		if i, err := os.Stat(p); err == nil && i.IsDir() && !slices.ContainsFunc(l, func(x files.Place) bool { return x.Path == p }) {
			l = append(l, files.Place{Name: k[1], Path: p})
		}
	}
	return append(l, files.Place{Name: "All folders", Path: "/"})
}
