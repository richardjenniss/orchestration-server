package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// Backups of services. A backup is the disk of the container and a small file
// that describes it. The disk holds only what differs from the Debian template,
// so a copy of that goes along once for each storage.
//
// No password is in the description. After a restore the service gets those that
// this server knows, see settle.

const (
	serviceBackups = "services" // folder on the storage
	servicePrefix  = "service:" // names one in a schedule: service:<ID>
	serviceFormat  = "orchestration-service-1"
)

// serviceCopy is what the .json file next to a backup holds.
type serviceCopy struct {
	Format   string         `json:"format"`
	Service  string         `json:"service"` // its ID
	Kind     string         `json:"kind"`
	Host     string         `json:"host"`
	Address  string         `json:"address"`
	VLAN     int            `json:"vlan,omitempty"`
	Cores    int            `json:"cores"`
	MemoryMB int            `json:"memoryMb"`
	DiskGB   int            `json:"diskGb"`
	Version  string         `json:"version"`
	App      string         `json:"app"` // user of the program's local login
	Base     string         `json:"base,omitempty"`
	Rights   []groupRight   `json:"rights,omitempty"`
	Wiki     *wikiService   `json:"wiki,omitempty"`
	Flow     *flowService   `json:"netflow,omitempty"`
	Zabbix   *zabbixService `json:"zabbix,omitempty"`
	MQTT     *mqttService   `json:"mqtt,omitempty"`
	Node     *nodeService   `json:"nodered,omitempty"`
	Home     *homeService   `json:"home,omitempty"`
	Syslog   *syslogService `json:"syslog,omitempty"`
	Template Template       `json:"template"`
	Debian   string         `json:"debian"` // file with the copy of the template
	Made     time.Time      `json:"made"`
	Schedule string         `json:"schedule,omitempty"`
}

type serviceBackupView struct {
	Storage     string    `json:"storage"`
	StorageName string    `json:"storageName"`
	File        string    `json:"file"`
	Size        int64     `json:"size"`
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Service     string    `json:"service"`
	Host        string    `json:"host"`
	Address     string    `json:"address"`
	Version     string    `json:"version"`
	Made        time.Time `json:"made"`
	copy        serviceCopy
}

func (c *serviceCopy) check() error {
	v := &Service{ID: c.Service, Kind: c.Kind, Host: c.Host, Address: c.Address, MAC: "52:54:00:00:00:01", Cores: c.Cores, MemoryMB: c.MemoryMB, DiskGB: c.DiskGB, File: "x", Template: c.Template.ID,
		Linux: sealedLogin{User: svc.LocalUser}, LDAP: &ldapService{Base: c.Base}}
	switch c.Kind {
	case svcGLPI:
		v.GLPI = &glpiService{Rights: c.Rights}
	case svcWiki:
		v.Wiki = c.Wiki
	case svcFlow:
		v.Flow = c.Flow
	case svcZabbix:
		v.Zabbix = c.Zabbix
	case svcMQTT:
		v.MQTT = c.MQTT
	case svcNodeRED:
		v.Node = c.Node
	case svcHome:
		v.Home = c.Home
	case svcSyslog:
		v.Syslog = c.Syslog
	case svcWazuh:
		v.Wazuh = &wazuhService{Rights: c.Rights}
	}
	if c.Format != serviceFormat || c.Made.IsZero() || checkFilePath(c.Debian) != nil || checkFilePath(c.Template.File) != nil {
		return errors.New("the description of this backup is damaged")
	}
	if (&State{Services: []*Service{v}}).checkServices() != nil {
		return errors.New("the description of this backup is damaged")
	}
	return nil
}

// serviceCopies lists the backups of services on a storage, the newest first.
func serviceCopies(dir string) ([]serviceBackupView, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	d, err := root.Open(serviceBackups)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	var out []serviceBackupView
	for _, n := range names {
		file, ok := strings.CutSuffix(n, ".json")
		if !ok || !strings.HasSuffix(file, ".qcow2") || hidden(n) {
			continue
		}
		p := path.Join(serviceBackups, file)
		fi, err := root.Stat(p)
		if err != nil {
			continue
		}
		f, err := root.Open(p + ".json")
		if err != nil {
			continue
		}
		var c serviceCopy
		err = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&c)
		f.Close()
		if err != nil || c.check() != nil {
			continue
		}
		out = append(out, serviceBackupView{File: p, Size: fi.Size(), Kind: c.Kind, Name: serviceKinds[c.Kind].Name, Service: c.Service, Host: c.Host, Address: c.Address, Version: c.Version, Made: c.Made, copy: c})
	}
	slices.SortFunc(out, func(a, b serviceBackupView) int { return b.Made.Compare(a.Made) })
	return out, err
}

func (s *Server) listServiceBackups() []serviceBackupView {
	out := []serviceBackupView{}
	for _, x := range s.store.Get().Storages {
		if !x.forBackups() || !s.storage.Live(x.ID).Online {
			continue
		}
		l, _ := serviceCopies(filepath.Join(s.cfg.StorageDir, x.ID))
		for _, b := range l {
			b.Storage, b.StorageName = x.ID, x.Name
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b serviceBackupView) int { return b.Made.Compare(a.Made) })
	return out
}

// backupService copies a service to a storage. Its container stops for that,
// because only then all files fit together, and starts again right after.
func (s *Server) backupService(ctx context.Context, id, storage string, x *Schedule) (file string, err error) {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return "", errNoService
	}
	t := st.template(v.Template)
	to := st.storage(storage)
	if t == nil || to == nil {
		return "", errors.New("the storage was removed")
	}
	if !to.forBackups() {
		return "", fmt.Errorf("storage %q is not for backups", to.Name)
	}
	for _, id := range []string{v.Storage, t.Storage, storage} {
		if l := s.storage.Live(id); !l.Online {
			return "", fmt.Errorf("storage %q is not available: %s", cmp.Or(st.storage(id), &Storage{Name: "?"}).Name, l.Error)
		}
	}
	dir := filepath.Join(s.cfg.StorageDir, storage)

	// The template first, while the service still runs.
	debian := path.Join(serviceBackups, "debian-"+t.ID+".squashfs")
	if fi, err := os.Stat(filepath.Join(dir, debian)); err != nil || fi.Size() != t.Size {
		w, err := s.createBackupFile(storage, debian, t.Size)
		if err != nil {
			return "", fmt.Errorf("the template could not be copied: %w", err)
		}
		defer w.Abort()
		if err := copyFile(ctx, filepath.Join(s.cfg.StorageDir, t.Storage, t.File), filepath.Join(dir, w.tmp), func(int64) {}); err != nil {
			return "", err
		}
		if err := w.Commit(); err != nil {
			return "", err
		}
	}

	src := filepath.Join(s.cfg.StorageDir, v.Storage, v.File)
	fi, err := os.Stat(src)
	if err != nil {
		return "", errors.New("the disk of this service is missing")
	}
	made := time.Now()
	file = path.Join(serviceBackups, v.Host+"-"+made.In(st.zone()).Format("20060102-150405")+".qcow2")
	w, err := s.createBackupFile(storage, file, fi.Size()/2)
	if err != nil {
		return "", err
	}
	defer w.Abort()
	ran := s.svc.running(id)
	if err := s.stopService(ctx, id); err != nil {
		return "", err
	}
	cerr := command(ctx, "qemu-img", "convert", "-f", "qcow2", "-O", "qcow2", "-c", "-o", "compression_type=zstd", "--", src, filepath.Join(dir, w.tmp))
	// It has the hashed passwords and the data of the service.
	if cerr == nil {
		os.Chmod(filepath.Join(dir, w.tmp), 0o600)
	}
	if ran { // also when the copy failed or was stopped
		if err := s.startService(context.WithoutCancel(ctx), id); err != nil {
			cerr = errors.Join(cerr, fmt.Errorf("the service could not be started again: %w", err))
		}
	}
	if err := cmp.Or(ctx.Err(), cerr); err != nil {
		return "", err
	}
	if err := w.Commit(); err != nil {
		return "", err
	}
	c := serviceCopy{Format: serviceFormat, Service: v.ID, Kind: v.Kind, Host: v.Host, Address: v.Address, VLAN: v.VLAN, Cores: v.Cores, MemoryMB: v.MemoryMB, DiskGB: v.DiskGB, Version: v.Version, App: v.App.User, Template: *t, Debian: debian, Made: made}
	if v.LDAP != nil {
		c.Base = v.LDAP.Base
	}
	if r := v.rights(); r != nil {
		c.Rights = *r
	}
	if v.Wiki != nil {
		w := *v.Wiki
		w.Copied = time.Time{}
		c.Wiki = &w
	}
	if v.Flow != nil {
		f := *v.Flow
		f.Routers = nil
		c.Flow = &f
	}
	if v.Zabbix != nil {
		z := *v.Zabbix
		z.Password, z.Hosts, z.Open = nil, nil, nil
		c.Zabbix = &z
	}
	if v.MQTT != nil {
		c.MQTT = v.MQTT.withoutSecrets()
	}
	c.Node, c.Home = v.Node, v.Home
	if v.Syslog != nil {
		l := *v.Syslog
		l.Routers = nil
		c.Syslog = &l
	}
	if x != nil {
		c.Schedule = x.ID
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	j, err := s.createBackupFile(storage, file+".json", int64(len(b)))
	if err == nil {
		defer j.Abort()
		if _, err = j.Write(b); err == nil {
			err = j.Commit()
		}
	}
	if err != nil {
		s.removeFile(storage, file) // nobody would know what it is
		return "", err
	}
	return file, nil
}

// serviceItems are for a schedule.
func (s *State) serviceItems() (l []*RunItem) {
	for _, v := range s.Services {
		if v.State == svcReady {
			l = append(l, &RunItem{Drive: servicePrefix + v.ID, Name: v.name(), State: proto.JobWaiting})
		}
	}
	return l
}

// backupScheduled is one item of a schedule.
func (s *Server) backupScheduled(ctx context.Context, x *Schedule, i *RunItem) error {
	id := strings.TrimPrefix(i.Drive, servicePrefix)
	v := s.store.Get().service(id)
	if v == nil {
		return fmt.Errorf("%w: it was deleted meanwhile", errSkipItem)
	}
	done := make(chan error, 1)
	if _, err := s.serviceTask(ctx, id, "Back up "+v.name(), true, func(tctx context.Context, t *work) error {
		tctx, cancel := context.WithCancel(tctx)
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		file, err := s.backupService(tctx, id, x.Storage, x)
		if err == nil {
			i.File = file
			if fi, serr := os.Stat(filepath.Join(s.cfg.StorageDir, x.Storage, file)); serr == nil {
				i.Bytes = uint64(fi.Size())
			}
		}
		done <- err
		return err
	}); err != nil {
		return err
	}
	if err := <-done; err != nil {
		if ctx.Err() != nil {
			return errRunCanceled
		}
		return err
	}
	return s.pruneFiles(ctx, x, i.File, func(root string) ([]string, error) {
		l, err := serviceCopies(root)
		var out []string
		for _, b := range l {
			if b.copy.Schedule == x.ID && b.Service == id {
				out = append(out, b.File)
			}
		}
		return out, err
	})
}

// ---- restore ----

type serviceRestore struct {
	Storage string `json:"storage"` // of the backup
	File    string `json:"file"`
	// For a service that is not there any more.
	Host    string `json:"host"`
	Address string `json:"address"`
	Place   string `json:"place"` // the storage for its disk
}

// restoreService puts the state of a backup back. When there is a service of
// this kind, it is replaced. Otherwise it is made new.
func (s *Server) restoreService(from context.Context, in serviceRestore) (id, task string, err error) {
	l := s.listServiceBackups()
	i := slices.IndexFunc(l, func(b serviceBackupView) bool { return b.Storage == in.Storage && b.File == in.File })
	if i < 0 {
		return "", "", errors.New("that backup is not there any more")
	}
	c := l[i].copy
	old := s.store.Get().serviceOf(c.Kind)
	if old == nil {
		v := newService(c.Kind)
		v.State, v.Cores, v.MemoryMB, v.DiskGB, v.VLAN, v.Version = svcReady, c.Cores, c.MemoryMB, c.DiskGB, c.VLAN, c.Version
		v.Storage, v.Template = in.Place, c.Template.ID
		v.App.User = cmp.Or(c.App, v.App.User)
		if v.LDAP != nil {
			v.LDAP.Base = c.Base
		}
		if v.Wiki != nil && c.Wiki != nil {
			v.Wiki = c.Wiki
		}
		if v.Flow != nil && c.Flow != nil {
			v.Flow = c.Flow
		}
		if v.Zabbix != nil && c.Zabbix != nil {
			z := *c.Zabbix
			z.Password, z.Hosts, z.Open = nil, nil, nil
			v.Zabbix = &z
		}
		if v.MQTT != nil && c.MQTT != nil {
			v.MQTT = c.MQTT
		}
		if v.Node != nil && c.Node != nil {
			v.Node = c.Node
		}
		if v.Home != nil && c.Home != nil {
			v.Home = c.Home
		}
		if v.Syslog != nil && c.Syslog != nil {
			v.Syslog = c.Syslog
		}
		if r := v.rights(); r != nil && len(c.Rights) > 0 {
			*r = c.Rights
		}
		if err := s.addService(v, cmp.Or(in.Host, c.Host), cmp.Or(in.Address, c.Address)); err != nil {
			return "", "", err
		}
		id = v.ID
	} else {
		if old.State != svcReady {
			return "", "", errors.New("delete the failed deployment first")
		}
		id = old.ID
	}
	s.changed()
	task, err = s.serviceTask(from, id, "Restore "+serviceKinds[c.Kind].Name+" from "+c.Made.In(s.store.Get().zone()).Format("2006-01-02 15:04"), false, func(ctx context.Context, t *work) error {
		err := s.restoreSteps(ctx, id, in, c)
		if err != nil && old == nil {
			if h, herr := s.svc.containers(); herr == nil && h.Running(id) {
				h.Stop(context.WithoutCancel(ctx), id, true)
			}
			s.releaseFor(id)
			if v := s.store.Get().service(id); v != nil {
				s.dropDisk(v)
			}
			s.store.Update(func(st *State) error {
				st.Services = slices.DeleteFunc(st.Services, func(v *Service) bool { return v.ID == id })
				return nil
			})
		}
		s.changed()
		return err
	})
	if err != nil && old == nil {
		s.store.Update(func(st *State) error {
			st.Services = slices.DeleteFunc(st.Services, func(v *Service) bool { return v.ID == id })
			return nil
		})
	}
	return id, task, err
}

func (s *Server) restoreSteps(ctx context.Context, id string, in serviceRestore, c serviceCopy) error {
	if err := s.bridgeNetwork(ctx); err != nil {
		return err
	}
	dir := filepath.Join(s.cfg.StorageDir, in.Storage)
	v := s.store.Get().service(id)
	if v == nil {
		return errNoService
	}
	if err := s.addressFree(ctx, v.Address, v.MAC); err != nil {
		return err
	}
	if err := s.restoreTemplate(ctx, dir, v.Storage, c); err != nil {
		return err
	}
	src := filepath.Join(dir, in.File)
	if err := plainQcow2(ctx, src); err != nil {
		return err
	}
	if err := s.stopService(ctx, id); err != nil {
		return err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	w, err := s.createFile(v.Storage, v.File, fi.Size(), true)
	if err != nil {
		return err
	}
	defer w.Abort()
	if err := command(ctx, "qemu-img", "convert", "-f", "qcow2", "-O", "qcow2", "--", src, filepath.Join(w.root.Name(), w.tmp)); err != nil {
		return err
	}
	if err := w.Commit(); err != nil {
		return err
	}
	if err := s.store.Update(func(st *State) error {
		v := st.service(id)
		if v == nil {
			return errNoService
		}
		v.Applied, v.Template, v.DiskGB, v.Version, v.On = nil, c.Template.ID, max(v.DiskGB, c.DiskGB), c.Version, true
		if v.LDAP != nil {
			v.LDAP.Base = c.Base
		}
		if v.Wiki != nil {
			v.Wiki.Copied = time.Time{}
		}
		if v.Zabbix != nil { // it is as it was then
			z := *v.Zabbix
			z.Hosts = nil
			v.Zabbix = &z
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.startService(ctx, id); err != nil {
		return err
	}
	if err := s.settle(ctx, id); err != nil {
		return err
	}
	if err := s.answers(ctx, id); err != nil {
		return err
	}
	st := s.store.Get()
	if v.Kind == svcGLPI && st.GLPI == nil {
		return s.fillGLPI(ctx, id, true)
	}
	if v.Kind == svcWazuh {
		return s.wazuhRestored(ctx, id)
	}
	if v.Kind == svcLDAP { // the others have accounts in it that the backup may not know
		return s.store.Update(func(st *State) error {
			for _, x := range st.Services {
				if x.ID != id {
					x.Applied = without(x.Applied, "ldap", "app")
				}
			}
			return nil
		})
	}
	return nil
}

func without(l map[string]string, keys ...string) map[string]string {
	out := map[string]string{}
	for k, v := range l {
		if !slices.Contains(keys, k) {
			out[k] = v
		}
	}
	return out
}

// restoreTemplate makes sure that the very template of a backup is there.
func (s *Server) restoreTemplate(ctx context.Context, dir, place string, c serviceCopy) error {
	st := s.store.Get()
	old := st.template(c.Template.ID)
	if old != nil {
		if fi, err := os.Stat(filepath.Join(s.cfg.StorageDir, old.Storage, old.File)); err == nil && fi.Size() == c.Template.Size {
			return nil
		}
		place = old.Storage
	}
	src := filepath.Join(dir, c.Debian)
	fi, err := os.Stat(src)
	if err != nil || fi.Size() != c.Template.Size {
		return errors.New("the copy of the container template that belongs to this backup is missing or damaged")
	}
	t := c.Template
	t.Storage, t.File = place, path.Join(templateFolder, t.ID+".squashfs")
	w, err := s.createFile(place, t.File, t.Size, true)
	if err != nil {
		return err
	}
	defer w.Abort()
	if err := copyFile(ctx, src, filepath.Join(w.root.Name(), w.tmp), func(int64) {}); err != nil {
		return err
	}
	if err := w.Commit(); err != nil {
		return err
	}
	return s.store.Update(func(st *State) error {
		if x := st.template(t.ID); x != nil {
			x.Storage, x.File = t.Storage, t.File
			return nil
		}
		name := t.Name
		for n := 2; st.freeTemplateName(t.ID, t.Name) != nil; n++ {
			t.Name = fmt.Sprintf("%s (%d)", name, n)
		}
		st.Templates = append(st.Templates, &t)
		return nil
	})
}

// plainQcow2 refuses a file that points to other files, which someone with access
// to the storage could use to read this server's own.
func plainQcow2(ctx context.Context, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, 80)
	if _, err := io.ReadFull(f, b); err != nil || string(b[:4]) != "QFI\xfb" {
		return errors.New("the backup is damaged")
	}
	// Offset of the name of a backing file, and the feature "data in another file".
	if slices.ContainsFunc(b[8:16], func(x byte) bool { return x != 0 }) || b[79]&4 != 0 {
		return errors.New("the backup refers to another file, so it is not used")
	}
	return nil
}
