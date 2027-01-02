package winagent

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unzip"
)

// Packages that are files on one of the server's storages.

// errRefused is the server's own answer, so that trying again is no use.
type errRefused string

func (e errRefused) Error() string { return string(e) }

// openFile asks the server for a file, from a position on. It also returns the
// size of the whole file.
func (a *Agent) openFile(ctx context.Context, f proto.WinFile, from int64) (io.ReadCloser, int64, error) {
	var err error
	for _, addr := range a.addresses() {
		u := url.URL{Scheme: "https", Host: addr, Path: "/winagent/files/" + f.Storage + "/" + f.Path}
		var req *http.Request
		if req, err = http.NewRequestWithContext(ctx, "GET", u.String(), nil); err != nil {
			return nil, 0, err
		}
		req.Header = a.header()
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
		var res *http.Response
		if res, err = a.http.Do(req); err != nil {
			continue
		}
		if res.StatusCode == http.StatusOK && from == 0 {
			return res.Body, res.ContentLength, nil
		}
		if res.StatusCode == http.StatusPartialContent {
			return res.Body, from + res.ContentLength, nil
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		res.Body.Close()
		if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusForbidden {
			return nil, 0, errRefused(strings.TrimSpace(string(b)))
		}
		err = fmt.Errorf("the server answered %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	return nil, 0, err
}

// virtioDrivers asks the server for the VirtIO drivers for this Windows.
func (a *Agent) virtioDrivers(ctx context.Context, dir string) error {
	server := "0"
	if strings.Contains(a.m.hello().OS, "Server") {
		server = "1"
	}
	var err error
	for _, addr := range a.addresses() {
		var req *http.Request
		if req, err = http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("https://%s/winagent/virtio?build=%d&server=%s", addr, a.m.build(), server), nil); err != nil {
			return err
		}
		req.Header = a.header()
		var res *http.Response
		if res, err = a.http.Do(req); err == nil {
			err = saveZip(res, dir)
			res.Body.Close()
			return err
		}
	}
	return err
}

// jobInput saves the text that the server has for a job.
func (a *Agent) jobInput(ctx context.Context, job, file string) error {
	return a.retry(ctx, func(addr string) error {
		req, err := http.NewRequestWithContext(ctx, "GET", "https://"+addr+"/winagent/data/"+job, nil)
		if err != nil {
			return err
		}
		req.Header = a.header()
		res, err := a.http.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if err := answerError(res); err != nil {
			return err
		}
		f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, res.Body)
		return errors.Join(err, f.Close())
	})
}

// jobOutput sends the server what a job wrote.
func (a *Agent) jobOutput(ctx context.Context, job, file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return errors.New("the command wrote no result")
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	z.Write(b)
	if err := z.Close(); err != nil {
		return err
	}
	return a.retry(ctx, func(addr string) error {
		req, err := http.NewRequestWithContext(ctx, "POST", "https://"+addr+"/winagent/result/"+job, bytes.NewReader(packed.Bytes()))
		if err != nil {
			return err
		}
		req.Header = a.header()
		req.Header.Set("Content-Type", "application/gzip")
		res, err := a.http.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		return answerError(res)
	})
}

// answerError is the server's own text when it refused something.
func answerError(res *http.Response) error {
	if res.StatusCode < 300 {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 500))
	return errRefused(cmp.Or(strings.TrimSpace(string(b)), "the server answered "+res.Status))
}

// retry tries each address of the server, and again after a while, because
// setting up a server can interrupt its network.
func (a *Agent) retry(ctx context.Context, do func(addr string) error) error {
	for tries := 1; ; tries++ {
		var err error
		for _, addr := range a.addresses() {
			var no errRefused
			if err = do(addr); err == nil || errors.As(err, &no) {
				return err
			}
		}
		if tries == 6 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryWait):
		}
	}
}

func saveZip(res *http.Response, dir string) error {
	const room = 300 << 20
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		return errors.New(strings.TrimSpace(string(b)))
	}
	file := filepath.Join(dir, "drivers.zip")
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	_, err = io.Copy(f, io.LimitReader(res.Body, room))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return unzip.File(file, dir, room)
}

var (
	retryWait = 10 * time.Second
	stallTime = 2 * time.Minute
)

// download fetches a file. After a broken connection it goes on where it was.
func (r *jobRunner) download(ctx context.Context, f proto.WinFile, to string, progress func(done, size int64)) error {
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	defer out.Close()
	var done, size int64
	for tries := 0; ; tries++ {
		before := done
		err := func() error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			stalled := time.AfterFunc(stallTime, cancel)
			defer stalled.Stop()
			body, n, err := r.open(ctx, f, done)
			if err != nil {
				return err
			}
			defer body.Close()
			if size != 0 && n != size {
				return errRefused("the file was changed during the download")
			}
			size = n
			buf := make([]byte, 1<<20)
			for {
				n, err := body.Read(buf)
				if n > 0 {
					if _, err := out.Write(buf[:n]); err != nil {
						return errRefused("the file can't be saved on this PC: " + err.Error())
					}
					done += int64(n)
					stalled.Reset(stallTime)
					progress(done, size)
				}
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
			}
		}()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && done == size {
			return out.Close()
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		var no errRefused
		if errors.As(err, &no) {
			return err
		}
		if done > before {
			tries = 0
		}
		if tries >= 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryWait):
		}
	}
}

// Exit codes of Windows' own installers.
const (
	okRestart      = restartCode // ERROR_SUCCESS_REBOOT_REQUIRED
	restartStarted = 1641
	otherInstall   = 1618
	otherVersion   = 1638

	updateInstalled     = 0x00240006 // WU_S_ALREADY_INSTALLED
	updateNotApplicable = 0x80240017 // WU_E_NOT_APPLICABLE
	packageNotFitting   = 0x800F081E // CBS_E_NOT_APPLICABLE
	packageBaseline     = 0x800F0838 // an earlier update is missing
)

var errNotFitting = errors.New("This update is not for this version of Windows")

var fileErrors = map[uint32]string{
	otherInstall:    "Another installation is running on this PC. Try again later",
	otherVersion:    "Another version of this program is installed",
	1601:            "The Windows Installer service can't be reached",
	1602:            "The installation was canceled at the PC",
	1603:            "The installer failed",
	1619:            "The installer can't be opened. The file may be damaged",
	1620:            "The installer can't be opened. The file may be damaged",
	1625:            "A policy on this PC forbids it",
	1633:            "This installer is not for this kind of processor",
	1639:            "The options of this package are not valid",
	packageBaseline: "An earlier update that this one builds on is missing. Add its file to the package, before this one",
	0x800F0823:      "An earlier update that this one builds on is missing. Add its file to the package, before this one",
	0x800F0831:      "An earlier update that this one builds on is missing, or Windows' own files are damaged",
	0x800F0922:      "Windows could not finish the installation of this update",
	0x80070070:      "The drive of this PC is full",
	112:             "The drive of this PC is full",
	0x8007000D:      "The file is damaged, or not an update",
	13:              "The file is damaged, or not an update",
	0x80070002:      "The file is damaged, or not an update",
	11:              "The file is damaged, or not an update", // DISM says it this way
	0x8007000B:      "The file is damaged, or not an update",
	0x80070422:      "The Windows Update service is turned off on this PC",
	1058:            "The Windows Update service is turned off on this PC",
	0x800F082F:      "The PC must restart before this can be installed",
	0x80070BC9:      "The PC must restart before this can be installed",
	0x800F0805:      "The file is damaged, or not an update",
	0x800F0954:      "Windows Update can't be reached for a part of this update",
}

func fileError(code uint32) error {
	if code == updateNotApplicable || code == packageNotFitting {
		return errNotFitting
	}
	if s := fileErrors[code]; s != "" {
		return errors.New(s)
	}
	if code > 0xFFFF {
		return fmt.Errorf("Windows reported error 0x%08X", code)
	}
	return fmt.Errorf("the installer ended with exit code %d", code)
}

// installFiles gets a package's files from the server and installs them.
func (r *jobRunner) installFiles(ctx context.Context, p proto.WinPackage, title string) (detail, output string, restart bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	dir, err := os.MkdirTemp(r.m.tempDir(), "job-")
	if err != nil {
		return "", "", false, err
	}
	defer os.RemoveAll(dir)
	var paths []string
	for i, f := range p.Files {
		to := filepath.Join(dir, f.Name())
		last := time.Time{}
		err := r.download(ctx, f, to, func(done, size int64) {
			if time.Since(last) < time.Second {
				return
			}
			last = time.Now()
			r.set(false, func(s *proto.WinJobStatus) {
				s.Step = fmt.Sprintf("Downloading %s, file %d of %d, %d%%", title, i+1, len(p.Files), 100*done/max(1, size))
			})
		})
		if err != nil {
			return "", "", false, fmt.Errorf("%s could not be downloaded from the server: %w", f.Name(), err)
		}
		paths = append(paths, to)
	}
	r.set(false, func(s *proto.WinJobStatus) { s.Step = "Installing " + title })
	out := &tail{max: itemOutput}
	line := func(l string) {
		if l = cleanLine(l); l != "" && !strings.HasPrefix(l, "[=") && !strings.HasPrefix(l, "[ ") {
			out.add(l)
		}
	}
	var code int
	switch proto.FileKind(p.Files[0].Path) {
	case proto.FileUpdate:
		detail, restart, err = r.installUpdates(ctx, paths, line)
		if ctx.Err() != nil {
			err = errors.New("the installation took longer than six hours and was stopped")
		}
		return detail, out.String(), restart, err
	case proto.FileMSI:
		code, err = r.m.runLine(ctx, line, filepath.Join(os.Getenv("SystemRoot"), "System32", "msiexec.exe"), `/i "`+paths[0]+`" /qn /norestart ALLUSERS=1 `+p.Args)
	case proto.FileEXE:
		code, err = r.m.runLine(ctx, line, paths[0], p.Args)
	default:
		err = errors.New("this kind of file can't be installed")
	}
	if ctx.Err() != nil {
		err = errors.New("the installation took longer than six hours and was stopped")
	}
	if err != nil {
		return "", out.String(), false, err
	}
	switch uint32(code) {
	case 0:
		return "Installed", out.String(), false, nil
	case okRestart, restartStarted:
		return "Installed. The PC must restart to finish", out.String(), true, nil
	}
	return "", out.String(), false, fileError(uint32(code))
}

// installUpdates installs .msu and .cab files in their order. An earlier one
// may not fit any more when a newer one is installed, so only the last one has
// to. All are in one folder, where DISM finds those that it needs first.
func (r *jobRunner) installUpdates(ctx context.Context, paths []string, line func(string)) (detail string, restart bool, err error) {
	// Before Windows 11, DISM can't install .msu files on a running Windows.
	wusa := func(p string) bool { return strings.EqualFold(filepath.Ext(p), ".msu") && r.m.build() < 22000 }
	before, changed := "", false
	if !slices.ContainsFunc(paths, wusa) {
		before = r.packages(ctx)
	}
	for i, p := range paths {
		name, args := "dism.exe", []string{"/Online", "/English", "/Quiet", "/NoRestart", "/Add-Package", "/PackagePath:" + p}
		if wusa(p) {
			name, args = "wusa.exe", []string{p, "/quiet", "/norestart"}
		}
		line(filepath.Base(p) + ":")
		if !nameFits(filepath.Base(p), runtime.GOARCH, r.m.build()) {
			line(errNotFitting.Error())
			if i < len(paths)-1 {
				continue
			}
			return "", restart, errNotFitting
		}
		n, err := r.m.run(ctx, nil, line, name, args...)
		if err != nil || ctx.Err() != nil {
			return "", restart, errors.Join(err, ctx.Err())
		}
		code := uint32(n)
		switch code {
		case 0:
			changed = true
			line("Done")
			continue
		case okRestart, restartStarted:
			changed, restart = true, true
			line("Done, the PC must restart")
			continue
		case updateInstalled:
			line("Already installed")
			continue
		}
		err = fileError(code)
		line(err.Error())
		if errors.Is(err, errNotFitting) && i < len(paths)-1 {
			continue
		}
		return "", restart, err
	}
	switch {
	case restart:
		return "Installed. The PC must restart to finish", true, nil
	case !changed || before != "" && before == r.packages(ctx):
		if kb := kbRE.FindString(filepath.Base(paths[len(paths)-1])); kb != "" && strings.Contains(strings.ToLower(before), strings.ToLower(kb)) {
			return "Already installed", false, nil
		}
		return "Nothing to install. This update or a newer one is there already, or it is not for this version of Windows", false, nil
	}
	return "Installed", false, nil
}

var (
	kbRE   = regexp.MustCompile(`(?i)kb[0-9]{6,}`)
	archRE = regexp.MustCompile(`(?i)[-_](x64|x86|arm64)([-_.]|$)`)
	verRE  = regexp.MustCompile(`(?i)^windows(10|11)\.0-`)
)

// nameFits looks at the name that Microsoft gives an update, as in
// windows11.0-kb5143579-x64_1611.msu. Windows 11 says "done" for an update that
// is for another processor.
func nameFits(name, arch string, build int) bool {
	if m := archRE.FindStringSubmatch(name); m != nil && !strings.EqualFold(m[1], map[string]string{"amd64": "x64", "386": "x86"}[arch]) && !strings.EqualFold(m[1], arch) {
		return false
	}
	m := verRE.FindStringSubmatch(name)
	return m == nil || build == 0 || (m[1] == "11") == (build >= 22000)
}

// packages is the list of what Windows itself consists of. DISM also reports
// success when there was nothing to do.
func (r *jobRunner) packages(ctx context.Context) string {
	var b strings.Builder
	code, err := r.m.run(ctx, nil, func(l string) { b.WriteString(l + "\n") }, "dism.exe", "/Online", "/English", "/Get-Packages", "/Format:List")
	if err != nil || code != 0 {
		return ""
	}
	return b.String()
}
