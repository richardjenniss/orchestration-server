package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// A volume is a disk that this server makes: a QCOW2 file on a storage, a
// volume of a thin storage, or an image in Ceph. A connection to other block
// storage is a place too, but its disks are made on the NAS or SAN itself.

const (
	imageDir = "root-images"
	copyDir  = "vm-copies"
	cephSnap = "root" // the snapshot of a root image in Ceph that the copies start from
)

type placeKind int

const (
	placeNone placeKind = iota
	placeStorage
	placeThin
	placeCeph
	placeSAN
)

func (s *State) placeKind(id string) placeKind {
	if s.storage(id) != nil {
		return placeStorage
	}
	if s.pool(id) != nil {
		return placeThin
	}
	if x := s.connection(id); x != nil {
		if x.Kind == proto.SANCeph {
			return placeCeph
		}
		return placeSAN
	}
	return placeNone
}

func (s *State) placeName(id string) string {
	if x := s.storage(id); x != nil {
		return x.Name
	}
	if x := s.pool(id); x != nil {
		return x.Name
	}
	if x := s.connection(id); x != nil {
		return x.Name
	}
	return "a missing place"
}

// roomIn refuses a place that is not there, or too full for more.
func (s *Server) roomIn(st *State, place string) error {
	percent := 0
	switch st.placeKind(place) {
	case placeStorage:
		l := s.storage.Live(place)
		if !l.Online {
			return fmt.Errorf("storage %q is not available: %s", st.placeName(place), l.Error)
		}
		if l.Total > 0 {
			percent = int((l.Total - min(l.Free, l.Total)) * 100 / l.Total)
		}
	case placeThin:
		l := s.poolLive(place)
		if !l.Online {
			return fmt.Errorf("thin storage %q is not available: %s", st.placeName(place), l.Error)
		}
		percent = int(max(l.Percent, l.Meta))
	case placeNone:
		return errors.New("the place for the disk is not there any more")
	}
	if percent >= fullAt {
		return fmt.Errorf("%s is %d%% full. Free some space first, because a VM stops when there is none left", st.placeName(place), percent)
	}
	return nil
}

// volumeFile is the name of a volume in its place, from a name without slashes.
func (s *State) volumeFile(place, dir, name string) string {
	if s.placeKind(place) == placeStorage {
		return dir + "/" + name + ".qcow2"
	}
	return name
}

// newVolume makes an empty disk.
func (s *Server) newVolume(place, file string, size uint64) error {
	st := s.store.Get()
	switch st.placeKind(place) {
	case placeStorage:
		return s.makeDisk(place, file, "qcow2", size)
	case placeThin:
		return s.lvm("lvcreate", "-y", "-V", fmt.Sprintf("%db", size), "--thinpool", poolLV, "-n", file, st.pool(place).VG())
	case placeCeph:
		_, err := s.rbd(st.connection(place), "create", "--size", fmt.Sprintf("%dB", size), file)
		return err
	}
	return errors.New("this server can't make disks there")
}

// sealVolume makes a finished root image ready for copies.
func (s *Server) sealVolume(place, file string) error {
	st := s.store.Get()
	switch st.placeKind(place) {
	case placeStorage:
		x := st.storage(place)
		if err := s.storage.hold(x); err != nil {
			return err
		}
		os.Chmod(filepath.Join(s.cfg.StorageDir, place, file), 0o444) // not every file system can
		return s.storage.release(x)
	case placeCeph:
		x := st.connection(place)
		if _, err := s.rbd(x, "snap", "create", file+"@"+cephSnap); err != nil {
			return err
		}
		_, err := s.rbd(x, "snap", "protect", file+"@"+cephSnap)
		return err
	}
	return nil
}

// linkVolume makes a copy on write of a root image in the same place.
func (s *Server) linkVolume(place, base, file string) error {
	st := s.store.Get()
	switch st.placeKind(place) {
	case placeStorage:
		w, err := s.createFile(place, file, 0, false)
		if err != nil {
			return err
		}
		defer w.Abort()
		if _, err := w.root.Stat(base); err != nil {
			return errors.New("the file of the root image is missing")
		}
		up, err := filepath.Rel(filepath.Dir(file), base)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
		defer cancel()
		// Relative to the new file, because clients see the storage in another folder.
		cmd := trace.Command(ctx, "qemu-img", "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", up, filepath.Join(w.root.Name(), w.tmp))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("the copy could not be made: %s", strings.TrimSpace(string(out)))
		}
		return w.Commit()
	case placeThin:
		vg := st.pool(place).VG()
		return s.lvm("lvcreate", "-y", "-s", "-kn", "-n", file, vg+"/"+base)
	case placeCeph:
		x := st.connection(place)
		pool := x.Pool
		if x.Namespace != "" {
			pool += "/" + x.Namespace
		}
		_, err := s.rbd(x, "clone", pool+"/"+base+"@"+cephSnap, pool+"/"+file)
		return err
	}
	return errors.New("copies that share the image are not possible there")
}

// dropVolume deletes a disk. One that is gone already is no error.
func (s *Server) dropVolume(place, file string, image bool) error {
	st := s.store.Get()
	switch st.placeKind(place) {
	case placeStorage:
		if err := s.removeFile(place, file); !errors.Is(err, errNoFile) {
			return err
		}
	case placeThin:
		if l := s.poolLive(place); !l.Online {
			return fmt.Errorf("thin storage %q is not available: %s", st.placeName(place), l.Error)
		}
		lv := st.pool(place).VG() + "/" + file
		if s.lvm("lvs", lv) != nil {
			return nil
		}
		return s.lvm("lvremove", "-f", "-y", lv)
	case placeCeph:
		x := st.connection(place)
		out, err := s.rbd(x, "ls", "--format", "json")
		if err != nil {
			return err
		}
		if !strings.Contains(out, `"`+file+`"`) {
			return nil
		}
		if image {
			if snaps, _ := s.rbd(x, "snap", "ls", "--format", "json", file); strings.Contains(snaps, `"`+cephSnap+`"`) {
				s.rbd(x, "snap", "unprotect", file+"@"+cephSnap) // says so when it was not protected
				if _, err := s.rbd(x, "snap", "rm", file+"@"+cephSnap); err != nil {
					return err
				}
			}
		}
		_, err = s.rbd(x, "rm", "--no-progress", file)
		return err
	}
	return nil
}

// rbd runs Ceph's own tool with the login of a connection.
func (s *Server) rbd(x *Connection, args ...string) (string, error) {
	a, done, err := s.rbdLogin(x)
	if err != nil {
		return "", err
	}
	defer done()
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	cmd := trace.Command(ctx, "rbd", append(a, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", errors.New("Ceph did not answer this server in time")
	}
	if err != nil {
		l := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return "", fmt.Errorf("Ceph refused it: %s", l[len(l)-1])
	}
	return string(out), nil
}

// rbdLogin returns the first arguments of rbd. They work until done is called.
func (s *Server) rbdLogin(x *Connection) (args []string, done func(), err error) {
	d, err := x.check(&Client{ID: 1, Name: "server", StorageKey: "server"}) // only the image can have a placeholder
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp("", "ceph-")
	if err != nil {
		return nil, nil, err
	}
	done = func() { os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			done()
		}
	}()
	auth := "none"
	if d.Password != "" {
		auth = "cephx"
	}
	conf := fmt.Sprintf("[global]\nmon_host = %s\nauth_client_required = %s\nkeyring = /dev/null\nlog_to_stderr = false\nrados_mon_op_timeout = 20\nrados_osd_op_timeout = 60\nclient_mount_timeout = 20\n", strings.Join(d.Hosts, ","), auth)
	if err := os.WriteFile(dir+"/conf", []byte(conf), 0o600); err != nil {
		return nil, nil, err
	}
	a := []string{"--conf", dir + "/conf", "--id", cmp.Or(d.User, "admin"), "--pool", d.Pool}
	if d.Namespace != "" {
		a = append(a, "--namespace", d.Namespace)
	}
	if d.Password != "" {
		if err := os.WriteFile(dir+"/key", []byte(d.Password), 0o600); err != nil {
			return nil, nil, err
		}
		a = append(a, "--keyfile", dir+"/key")
	}
	return a, done, nil
}

// planVolume says how a client reaches a volume.
func (s *Server) planVolume(st *State, c *Client, place, file, via string, write bool) (*diskPlan, error) {
	return s.planVolumeAs(st, c, c, place, file, via, write)
}

// planVolumeAs is for a client c with the names of another one on block storage.
func (s *Server) planVolumeAs(st *State, c, as *Client, place, file, via string, write bool) (*diskPlan, error) {
	p := &diskPlan{file: file, disk: proto.VMDisk{Kind: proto.DiskClone}}
	label := file[strings.LastIndex(file, "/")+1:] + " on " + st.placeName(place)
	// Several clients can read the same image.
	reader := ""
	if !write {
		reader = fmt.Sprintf("read|%d|", c.ID)
	}
	p.source = &proto.DiskSource{Label: label, Format: "raw", ReadOnly: !write}
	switch st.placeKind(place) {
	case placeStorage:
		p.source.File, p.source.Format = file, "qcow2"
		p.use = &DiskUse{Key: reader + "file|" + place + "|" + strings.ToLower(file), Label: label, Storage: place, File: file, Via: s.writeVia(c, st.storage(place))}
	case placeThin:
		if c.ID == hostID {
			via = proto.SANiSCSI // the kernel can hang with NVMe over TCP to itself
		}
		if via = cmp.Or(via, proto.SANiSCSI); via != proto.SANiSCSI && via != proto.SANNVMe {
			return nil, errors.New("unknown connection to the thin storage")
		}
		p.use = &DiskUse{Key: reader + "thin|" + place + "|" + file, Label: label, Pool: place, File: file, Via: via, ReadOnly: !write}
		p.source.SAN = exportOf(c, p.use).source(st)
	case placeCeph, placeSAN:
		x := st.connection(place)
		d, err := x.check(as)
		if err != nil {
			return nil, err
		}
		if x.Kind == proto.SANCeph {
			if d.Image = file; !write {
				d.Snapshot = cephSnap
			}
		}
		p.source.SAN = d
		p.source.Label = x.Name + ": " + sanPlace(d)
		p.use = &DiskUse{Key: reader + sanKey(d), Label: p.source.Label}
	default:
		return nil, errors.New("the place of a disk is not there any more")
	}
	return p, nil
}

// volumeBytes tells how large a file on a storage has grown.
func (s *Server) volumeBytes(place, file string) uint64 {
	if s.store.Get().placeKind(place) != placeStorage {
		return 0
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	out, _ := trace.Command(ctx, "qemu-img", "info", "-U", "--output=json", filepath.Join(s.cfg.StorageDir, place, file)).Output()
	var in struct {
		Actual uint64 `json:"actual-size"`
	}
	json.Unmarshal(out, &in)
	return in.Actual
}
