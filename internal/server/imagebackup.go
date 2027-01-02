package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Backups of root images. This server reads them itself, so no client is
// needed. An image never changes, so each version is copied once. Later runs
// of the schedule only check that copy again.

const imagePrefix = "image:" // names a version in a backup: image:<ID>/<number>

func imageSource(id string, n int) string { return fmt.Sprintf("%s%s/%d", imagePrefix, id, n) }

func (s *State) imageBySource(source string) (*RootImage, *ImageVersion) {
	p, ok := strings.CutPrefix(source, imagePrefix)
	id, num, _ := strings.Cut(p, "/")
	n, err := strconv.Atoi(num)
	x := s.image(id)
	if !ok || err != nil || x == nil || x.version(n) == nil {
		return nil, nil
	}
	return x, x.version(n)
}

func (s *State) imageItems() []*RunItem {
	var l []*RunItem
	for _, x := range s.Images {
		for _, v := range x.Versions {
			if v.State == imageReady {
				l = append(l, &RunItem{Drive: imageSource(x.ID, v.N), Name: fmt.Sprintf("%s, version %d", x.Name, v.N), State: proto.JobWaiting})
			}
		}
	}
	return l
}

var fileNameRE = regexp.MustCompile(`[^A-Za-z0-9]+`)

// backupImage is one item of a schedule.
func (s *Server) backupImage(ctx context.Context, x *Schedule, i *RunItem, note func(string)) error {
	st := s.store.Get()
	y, v := st.imageBySource(i.Drive)
	if v == nil || v.State != imageReady {
		return fmt.Errorf("%w: it was deleted meanwhile", errSkipItem)
	}
	to := st.storage(x.Storage)
	if to == nil {
		return errors.New("the storage was removed")
	}
	if l := s.storage.Live(x.Storage); !l.Online {
		return fmt.Errorf("storage %q is not available: %s", to.Name, l.Error)
	}
	if there, err := s.volumeThere(st, v.Place, v.File); err != nil {
		return err
	} else if !there {
		return errors.New("the disk of the root image is missing. Put it back from a backup, on the Root images page")
	}
	dir := filepath.Join(s.cfg.StorageDir, x.Storage)
	old, err := image.List(dir)
	if err != nil {
		return err
	}
	for _, f := range old {
		if f.Schedule != x.ID || f.Source != i.Drive || f.Made.Before(v.At) {
			continue
		}
		note("Checking the copy from " + f.Made.In(st.zone()).Format("2006-01-02"))
		if err := s.checkImageCopy(ctx, v, filepath.Join(dir, f.Path)); err == nil {
			i.File, i.Bytes = f.Path, f.Size
			return nil
		} else if ctx.Err() != nil {
			return errRunCanceled
		} else {
			s.events.add(ctx, 0, "Check "+f.Path, fmt.Errorf("%w. A new copy is made", err))
		}
	}

	ext := ".vhdx"
	method := image.QemuImg
	if st.placeKind(v.Place) == placeCeph {
		ext, method = ".img.zst", image.DD // Ceph's tool can only write a stream
	}
	made := time.Now()
	file := fmt.Sprintf("root-image-%s-v%d-%s%s", strings.Trim(fileNameRE.ReplaceAllString(y.Name, "-"), "-"), v.N, made.In(st.zone()).Format("20060102-150405"), ext)
	note("Copying")
	w, err := s.createBackupFile(x.Storage, file, int64(v.Stored))
	if err != nil {
		return err
	}
	defer w.Abort()
	tmp := filepath.Join(dir, w.tmp)
	err = s.writeImageCopy(ctx, v, tmp, w.f)
	if err == nil {
		err = w.f.Sync()
	}
	if err == nil {
		unix.Fadvise(int(w.f.Fd()), 0, 0, unix.FADV_DONTNEED) // so that it is really read from the drive
		note("Checking")
		err = s.checkImageCopy(ctx, v, tmp)
	}
	if ctx.Err() != nil {
		return errRunCanceled
	}
	if err != nil {
		if _, free := diskSpace(dir); free < 64<<20 {
			return errStorageFull
		}
		return err
	}
	if fi, err := w.f.Stat(); err == nil {
		i.Bytes = uint64(fi.Size())
	}
	if err := w.Commit(); err != nil {
		return err
	}
	i.File = file
	if err := s.describeImageCopy(x.Storage, file, image.Info{Method: method, Client: "Root image", Drive: i.Name, Made: made, Source: i.Drive, Schedule: x.ID, DriveBytes: v.Bytes, SectorBytes: 512}); err != nil {
		s.removeFile(x.Storage, file) // nobody would know what it is
		return err
	}
	return s.pruneFiles(ctx, x, file, func(root string) ([]string, error) {
		l, err := image.List(root)
		st := s.store.Get()
		var out []string
		for _, f := range l {
			if f.Schedule != x.ID || !strings.HasPrefix(f.Source, imagePrefix) {
				continue
			}
			// The only copy of a version that still exists is never an old one.
			if _, v := st.imageBySource(f.Source); f.Source == i.Drive || v == nil || f.Made.Before(v.At) {
				out = append(out, f.Path)
			}
		}
		return out, err
	})
}

func (s *Server) describeImageCopy(storage, file string, in image.Info) error {
	dir, err := os.MkdirTemp("", "image-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := in.Write(dir + "/info"); err != nil {
		return err
	}
	b, err := os.ReadFile(dir + "/info")
	if err != nil {
		return err
	}
	w, err := s.createBackupFile(storage, file+".json", int64(len(b)))
	if err != nil {
		return err
	}
	defer w.Abort()
	if _, err := w.Write(b); err != nil {
		return err
	}
	return w.Commit()
}

// volumePath is where this server itself can read a volume, and its format.
func (s *Server) volumePath(st *State, place, file string) (string, string, error) {
	switch st.placeKind(place) {
	case placeStorage:
		if l := s.storage.Live(place); !l.Online {
			return "", "", fmt.Errorf("storage %q is not available: %s", st.placeName(place), l.Error)
		}
		return filepath.Join(s.cfg.StorageDir, place, file), "qcow2", nil
	case placeThin:
		if l := s.poolLive(place); !l.Online {
			return "", "", fmt.Errorf("thin storage %q is not available: %s", st.placeName(place), l.Error)
		}
		lv := st.pool(place).VG() + "/" + file
		if err := s.lvm("lvchange", "-ay", "-K", lv); err != nil {
			return "", "", errors.New("the volume is missing, or its drive is not plugged in")
		}
		s.sys.run("udevadm", "settle", "--timeout=10")
		return "/dev/" + lv, "raw", nil
	}
	return "", "", errors.New("this server can't read disks there")
}

func (s *Server) writeImageCopy(ctx context.Context, v *ImageVersion, tmp string, f *os.File) error {
	st := s.store.Get()
	if st.placeKind(v.Place) == placeCeph {
		args, done, err := s.rbdLogin(st.connection(v.Place))
		if err != nil {
			return err
		}
		defer done()
		return pipe(nil, f, trace.Command(ctx, "rbd", append(args, "export", "--no-progress", v.File+"@"+cephSnap, "-")...), trace.Command(ctx, "zstd", "-q", "-T0", "-c"))
	}
	src, format, err := s.volumePath(st, v.Place, v.File)
	if err != nil {
		return err
	}
	return qemuImg(ctx, "convert", "-U", "-f", format, "-O", "vhdx", "-o", "subformat=dynamic", src, tmp)
}

// checkImageCopy reads a copy completely. One in a file is compared with the
// image, and a compressed one has checksums of its own.
func (s *Server) checkImageCopy(ctx context.Context, v *ImageVersion, file string) error {
	st := s.store.Get()
	if st.placeKind(v.Place) == placeCeph {
		if err := command(ctx, "zstd", "-q", "-t", file); err != nil {
			return errors.New("the backup is damaged")
		}
		return nil
	}
	src, format, err := s.volumePath(st, v.Place, v.File)
	if err != nil {
		return err
	}
	return qemuImg(ctx, "compare", "-U", "-q", "-f", format, "-F", "vhdx", src, file)
}

func qemuImg(ctx context.Context, args ...string) error {
	err := command(ctx, "qemu-img", args...)
	var exit *exec.ExitError
	if args[0] == "compare" && errors.As(err, &exit) && exit.ExitCode() == 1 {
		return errors.New("the copy is not the same as the root image")
	}
	return err
}

func command(ctx context.Context, name string, args ...string) error {
	out, err := trace.Command(ctx, name, args...).CombinedOutput()
	if t := strings.TrimSpace(string(out)); err != nil && t != "" {
		l := strings.Split(t, "\n")
		return fmt.Errorf("%s (%w)", strings.TrimPrefix(l[len(l)-1], name+": "), err)
	}
	return err
}

// pipe runs a | b.
func pipe(in, out *os.File, a, b *trace.Cmd) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	var ea, eb strings.Builder
	if in != nil {
		a.Stdin = in
	}
	a.Stdout, a.Stderr, b.Stdin, b.Stderr = w, &ea, r, &eb
	if out != nil {
		b.Stdout = out
	}
	err = a.Start()
	if err == nil {
		if err = b.Start(); err != nil {
			a.Process.Kill()
			a.Wait()
		}
	}
	w.Close()
	r.Close()
	if err != nil {
		return err
	}
	errA, errB := a.Wait(), b.Wait()
	a.Trace().Write([]byte(ea.String()))
	b.Trace().Write([]byte(eb.String()))
	for _, x := range []struct {
		err error
		out string
	}{{errB, eb.String()}, {errA, ea.String()}} {
		if x.err != nil {
			l := strings.Split(strings.TrimSpace(x.out), "\n")
			return fmt.Errorf("%s (%w)", l[len(l)-1], x.err)
		}
	}
	return nil
}

// ---- putting a lost image back ----

type imageBackup struct {
	Storage string    `json:"storage"`
	Name    string    `json:"name"` // of the storage
	File    string    `json:"file"`
	Made    time.Time `json:"made"`
	Size    uint64    `json:"size"`
}

// imageBackups lists the backups of a version on the storages of this server.
func (s *Server) imageBackups(id string, n int) []imageBackup {
	st, out := s.store.Get(), []imageBackup{}
	_, v := st.imageBySource(imageSource(id, n))
	if v == nil {
		return out
	}
	for _, x := range st.Storages {
		if !x.forBackups() || !s.storage.Live(x.ID).Online {
			continue
		}
		l, _ := image.List(filepath.Join(s.cfg.StorageDir, x.ID))
		for _, f := range l {
			if f.Source == imageSource(id, n) && !f.Made.Before(v.At) {
				out = append(out, imageBackup{x.ID, x.Name, f.Path, f.Made, f.Size})
			}
		}
	}
	return out
}

// startPutBack makes the volume of a version again, when it is lost. Copies
// that build on it work again, because its content is the same. It never
// overwrites a volume that is there. Another place is for when the old one is
// lost for good.
func (s *Server) startPutBack(ctx context.Context, id string, n int, storage, file, place string) error {
	st := s.store.Get()
	x, v := st.imageBySource(imageSource(id, n))
	if v == nil || v.State != imageReady {
		return errors.New("that root image does not exist any more")
	}
	if !slices.ContainsFunc(s.imageBackups(id, n), func(b imageBackup) bool { return b.Storage == storage && b.File == file }) {
		return errors.New("that backup is not there any more")
	}
	there, err := s.volumeThere(st, v.Place, v.File)
	if there {
		return errors.New("the root image is still there, so nothing has to be put back")
	}
	to := v.File
	if place == "" || place == v.Place {
		place = v.Place
	} else {
		to = st.volumeFile(place, imageDir, fmt.Sprintf("%s-v%d", id, n))
		if there, err = s.volumeThere(st, place, to); there {
			return errors.New("there is already a disk with its name in that place")
		}
	}
	if err != nil {
		return err
	}
	if (st.placeKind(place) == placeCeph) != strings.HasSuffix(file, ".zst") {
		return errors.New("a backup of a root image in Ceph can only go back to Ceph, and the others can't go there")
	}
	if err := s.roomIn(st, place); err != nil {
		return err
	}
	if _, busy := s.puttingBack.LoadOrStore(imageSource(id, n), true); busy {
		return errors.New("it is being put back already")
	}
	what := fmt.Sprintf("Put back version %d of the root image %s", n, x.Name)
	ctx, t := s.events.begin(values(s.ctx, ctx), 0, what)
	go func() {
		defer s.puttingBack.Delete(imageSource(id, n))
		err := s.putBack(ctx, v, place, to, filepath.Join(s.cfg.StorageDir, storage, file))
		if err == nil {
			err = s.updateVersion(id, n, func(v *ImageVersion) { v.Place, v.File = place, to })
		}
		t.end(err)
		s.changed()
	}()
	return nil
}

func (s *Server) volumeThere(st *State, place, file string) (bool, error) {
	switch st.placeKind(place) {
	case placeStorage:
		if l := s.storage.Live(place); !l.Online {
			return false, fmt.Errorf("storage %q is not available: %s", st.placeName(place), l.Error)
		}
		_, err := os.Stat(filepath.Join(s.cfg.StorageDir, place, file))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	case placeThin:
		if l := s.poolLive(place); !l.Online {
			return false, fmt.Errorf("thin storage %q is not available: %s", st.placeName(place), l.Error)
		}
		return s.lvm("lvs", st.pool(place).VG()+"/"+file) == nil, nil
	case placeCeph:
		out, err := s.rbd(st.connection(place), "ls", "--format", "json")
		return strings.Contains(out, `"`+file+`"`), err
	}
	return false, errors.New("the place of the root image is not there any more")
}

// putBack gives the volume its name only when it is complete.
func (s *Server) putBack(ctx context.Context, v *ImageVersion, place, file, from string) error {
	st := s.store.Get()
	part := file + "-part"
	switch st.placeKind(place) {
	case placeStorage:
		w, err := s.createFile(place, file, int64(v.Stored), false)
		if err != nil {
			return err
		}
		defer w.Abort()
		tmp := filepath.Join(w.root.Name(), w.tmp)
		if err := qemuImg(ctx, "convert", "-f", "vhdx", "-O", "qcow2", from, tmp); err != nil {
			return err
		}
		if err := qemuImg(ctx, "compare", "-q", "-f", "vhdx", "-F", "qcow2", from, tmp); err != nil {
			return err
		}
		if err := w.Commit(); err != nil {
			return err
		}
	case placeThin:
		s.dropVolume(place, part, false)
		if err := s.newVolume(place, part, v.Bytes); err != nil {
			return err
		}
		dev, _, err := s.volumePath(st, place, part)
		if err == nil {
			err = qemuImg(ctx, "convert", "-n", "-f", "vhdx", "-O", "raw", "--target-is-zero", from, dev)
		}
		if err == nil {
			err = qemuImg(ctx, "compare", "-q", "-f", "vhdx", "-F", "raw", from, dev)
		}
		if err == nil {
			err = s.lvm("lvrename", st.pool(place).VG(), part, file)
		}
		if err != nil {
			s.dropVolume(place, part, false)
			return err
		}
	case placeCeph:
		x := st.connection(place)
		s.dropVolume(place, part, false)
		args, done, err := s.rbdLogin(x)
		if err != nil {
			return err
		}
		defer done()
		err = pipe(nil, nil, trace.Command(ctx, "zstd", "-q", "-d", "-c", from), trace.Command(ctx, "rbd", append(args, "import", "--no-progress", "-", part)...))
		if err == nil {
			_, err = s.rbd(x, "mv", part, file)
		}
		if err != nil {
			s.dropVolume(place, part, false)
			return err
		}
	}
	return s.sealVolume(place, file)
}

func (s *Server) imageBackupRoutes(mux *http.ServeMux) {
	version := func(r *http.Request) int { n, _ := strconv.Atoi(r.PathValue("version")); return n }
	mux.HandleFunc("GET /api/images/{id}/{version}/backups", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.imageBackups(r.PathValue("id"), version(r)))
	})
	mux.HandleFunc("POST /api/images/{id}/{version}/put-back", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Storage string `json:"storage"`
			File    string `json:"file"`
			Place   string `json:"place"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if err := s.startPutBack(r.Context(), r.PathValue("id"), version(r), in.Storage, in.File, in.Place); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}
