package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Tests of backups. A schedule takes the newest backup of each drive on a storage,
// those first that were not tested for the longest time, and has one client restore
// them: see internal/agent/backuptest.go. Settings backups are opened here, in the
// same way as for a restore.

// BackupTest is what is known about the tests of one drive's backups.
type BackupTest struct {
	ID       string       `json:"id"` // made of the key
	Name     string       `json:"name"`
	Storage  string       `json:"storage"`
	File     string       `json:"file"` // the backup that was tested last
	Made     time.Time    `json:"made"`
	At       time.Time    `json:"at"`
	State    string       `json:"state"` // passed, failed or skipped
	Error    string       `json:"error,omitempty"`
	Steps    []TestedStep `json:"steps,omitempty"`
	Picture  bool         `json:"picture,omitempty"` // of the VM's screen
	LastGood time.Time    `json:"lastGood,omitzero"` // the last test that passed
	Times    []TestTime   `json:"times,omitempty"`   // of the tests that passed, oldest first
}

type TestedStep struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Detail  string `json:"detail,omitempty"`
	Seconds int64  `json:"seconds,omitempty"`
}

// TestTime shows whether a restore takes longer and longer.
type TestTime struct {
	At      time.Time `json:"at"`
	Seconds int64     `json:"seconds"` // of the restore alone
}

const (
	maxBackupTests = 300
	maxTestTimes   = 24
	settingsPrefix = "orchestration-settings-"
)

var backupTestRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

func backupTestID(storage, key string) string {
	h := sha256.Sum256([]byte(storage + "\n" + key))
	return fmt.Sprintf("%x", h[:8])
}

func (s *State) backupTest(id string) *BackupTest {
	for _, t := range s.BackupTests {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func (x *Schedule) validateTest(st *State) error {
	if d := st.storage(x.Storage); d == nil || !d.forBackups() {
		return errors.New("choose the storage with the backups")
	}
	c := st.client(x.Tester)
	if c == nil || c.ID == hostID {
		return errors.New("choose the client that runs the tests")
	}
	if x.Work != "" && (c.Inventory == nil || !slices.ContainsFunc(c.Inventory.Disks, func(d proto.Disk) bool {
		return !d.BootDrive && slices.ContainsFunc(d.Partitions, func(p proto.Partition) bool { return p.Path != "" && "drive:"+p.Path == x.Work && storageFS[p.FSType] })
	})) {
		return errors.New("choose where the test restores to. That drive is not in the client any more")
	}
	if x.Count < 0 || x.Count > 500 {
		return errors.New("the number of backups for each run must be between 0 and 500")
	}
	x.Targets, x.Parallel, x.Keep = Targets{Clients: []int{x.Tester}}, 1, 1
	x.Method, x.Password, x.Drives, x.Engine, x.Act, x.Thorough, x.VMDisks, x.OnlyDrives = "", "", "", "", "", false, false, nil
	return x.validateVisit(st)
}

// testable is a backup that can be tested.
type testable struct {
	key, name, file string
	made            time.Time
	settings        bool
	command         string // {source} is the backup
	bytes, total    uint64
	need            uint64
	boot            string
	tpm             []byte
	client          int // that the drive was in
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// standardRestore is the command of a method without changes. backup.js has the same.
func standardRestore(method, file string) string {
	const dd = "of=" + proto.VMDiskDevice + " bs=4M iflag=fullblock conv=fsync status=progress"
	switch low := strings.ToLower(file); {
	case method == image.QemuImg:
		return "qemu-img convert -n -f vhdx -O raw -p {source} " + proto.VMDiskDevice
	case method == image.Partclone:
		return "drive-image restore {source} " + proto.VMDiskDevice
	case strings.HasSuffix(low, ".zst"):
		return "zstd -q -d -c {source} | dd " + dd
	case strings.HasSuffix(low, ".gz"):
		return "gzip -d -c {source} | dd " + dd
	}
	return "dd if={source} " + dd
}

// testables lists the newest backup of each drive, service and schedule for settings.
func (s *Server) testables(st *State, storage string) ([]testable, error) {
	dir := filepath.Join(s.cfg.StorageDir, storage)
	l, err := image.List(dir)
	if err != nil {
		return nil, fmt.Errorf("the storage can't be read: %w", err)
	}
	var out []testable
	seen := map[string]bool{}
	add := func(t testable) {
		if !seen[t.key] {
			seen[t.key] = true
			out = append(out, t)
		}
	}
	for _, f := range l { // the newest first
		if f.DriveBytes == 0 {
			continue // its size is not known, and neither is what it is
		}
		t := testable{key: cmp.Or(f.Client, "?") + "|" + cmp.Or(f.Source, f.Drive, f.Path), file: f.Path, made: f.Made, command: standardRestore(f.Method, f.Path), bytes: f.DriveBytes, total: f.DriveBytes, need: f.DriveBytes, tpm: f.TPM}
		t.name = strings.Trim(f.Client+", "+f.Drive, ", ")
		if t.name == "" {
			t.name = f.Path
		}
		c := st.client(f.ClientID)
		if c == nil {
			if i := slices.IndexFunc(st.Clients, func(c *Client) bool { return f.Client != "" && c.Name == f.Client }); i >= 0 {
				c = st.Clients[i]
			}
		}
		if c != nil {
			t.client = c.ID
		}
		switch f.Method {
		case image.QemuImg:
			t.total, t.need = min(f.Size, f.DriveBytes), min(f.Size, f.DriveBytes)
		case image.Partclone:
			t.need = 0
			for _, p := range f.Parts {
				t.need += cmp.Or(p.Stream, p.Bytes)
			}
			t.need = min(t.need, f.DriveBytes)
		}
		// A root image would begin with its setup, and the disk of a container has no kernel.
		if !strings.HasPrefix(f.Source, imagePrefix) && ctOfDrive(f.Source) == "" {
			t.boot = f.Boot
		}
		add(t)
	}
	copies, err := serviceCopies(dir)
	if err != nil {
		return nil, err
	}
	for _, c := range copies {
		size := uint64(c.copy.DiskGB) << 30
		add(testable{key: servicePrefix + c.Service, name: c.Name + " (" + c.Host + ")", file: c.File, made: c.Made, command: "qemu-img convert -n -f qcow2 -O raw -p {source} " + proto.VMDiskDevice,
			bytes: size, total: size, need: min(size, uint64(c.Size)*4)}) // it is compressed
	}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range slices.Backward(names) { // the time is at the end of the name
		n := e.Name()
		rest, ok := strings.CutPrefix(n, settingsPrefix)
		id, _, ok2 := strings.Cut(rest, "-")
		if !ok || !ok2 || !strings.HasSuffix(n, ".json") || !e.Type().IsRegular() {
			continue
		}
		t := testable{key: "settings:" + id, name: "Settings of this server", file: n, settings: true}
		if fi, err := e.Info(); err == nil {
			t.made = fi.ModTime()
		}
		add(t)
	}
	return out, nil
}

// testItems chooses what a run tests.
func (s *Server) testItems(x *Schedule) ([]*RunItem, error) {
	st := s.store.Get()
	l, err := s.testables(st, x.Storage)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, errors.New("there are no backups on this storage that can be tested")
	}
	at := func(t testable) time.Time {
		if b := st.backupTest(backupTestID(x.Storage, t.key)); b != nil {
			return b.At
		}
		return time.Time{}
	}
	slices.SortStableFunc(l, func(a, b testable) int { return at(a).Compare(at(b)) })
	if x.Count > 0 {
		l = l[:min(len(l), x.Count)]
	}
	c := st.client(x.Tester)
	if c == nil {
		return nil, errors.New("the client that runs the tests was deleted. Choose another one")
	}
	var out []*RunItem
	for _, t := range l {
		i := &RunItem{Drive: t.key, Name: t.name, File: t.file, State: proto.JobWaiting}
		if !t.settings {
			i.Client, i.ClientName = c.ID, c.Name
		}
		out = append(out, i)
	}
	return out, nil
}

// testBackup is one item of a run on the client.
func (s *Server) testBackup(ctx context.Context, x *Schedule, i *RunItem, save func()) error {
	if i.Job == "" {
		if err := s.startBackupTest(ctx, x, i); err != nil {
			s.saveBackupTest(x, i, nil, err)
			return err
		}
		save()
	}
	rec, err := s.awaitJob(ctx, i.Client, proto.JobBackupTest, i.Job)
	if s.ctx.Err() != nil || errors.Is(err, errRunCanceled) {
		return err // it goes on after the restart, or says nothing about the backup
	}
	s.saveBackupTest(x, i, rec, err)
	return err
}

func (s *Server) startBackupTest(ctx context.Context, x *Schedule, i *RunItem) error {
	st := s.store.Get()
	l, err := s.testables(st, x.Storage)
	if err != nil {
		return err
	}
	k := slices.IndexFunc(l, func(t testable) bool { return t.key == i.Drive })
	if k < 0 {
		return errors.New("the backup was deleted meanwhile")
	}
	t := l[k] // perhaps a newer one by now
	i.File = t.file
	c := st.client(i.Client)
	if c == nil {
		return errors.New("the client was deleted")
	}
	if a := s.hub.get(c.ID); a != nil && a.version != Version {
		return fmt.Errorf("this client still runs version %s. Restart it, so that it loads the one of this server", a.version)
	}
	targets := s.backupTargets(st, c)
	from := slices.IndexFunc(targets, func(t BackupTarget) bool { return t.ID == "storage:"+x.Storage })
	if from < 0 {
		return errors.New("the storage with the backups was removed")
	}
	store := targets[from]
	if store.Problem != "" {
		return fmt.Errorf("storage %q is not available: %s", store.Name, store.Problem)
	}
	req := proto.StartBackupTest{ID: randomHex(8), Dir: store.Dir, File: t.file, Command: strings.Replace(t.command, "{source}", shellQuote(store.Dir+"/"+t.file), 1),
		Bytes: t.bytes, Total: t.total, Need: t.need, Folder: fmt.Sprintf(".orchestration-test-%d", c.ID), Boot: t.boot}
	j := &driveJob{cmd: proto.CmdBackupTest, what: "Test of the backup " + t.file, storage: store.storage, write: x.Work == "",
		rec: &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobBackupTest}, Drive: t.name, Target: store.Name, File: t.file, Writes: x.Work == ""}}
	if x.Work != "" {
		w := slices.IndexFunc(targets, func(t BackupTarget) bool { return t.ID == x.Work })
		if w < 0 {
			return errors.New("the drive that the test restores to is not in the client any more")
		}
		req.Device, j.drives = targets[w].device, []string{targets[w].Drive}
	}
	if t.boot == "uefi" && len(t.tpm) > 0 {
		req.TPM, _ = st.openTPM(t.tpm) // without it, Windows asks for the recovery key
	}
	// Only the keys of the PC that the drive was in.
	owner := st.client(t.client)
	for _, k := range st.BitLocker {
		if owner != nil && (k.Client == owner.ID || owner.has(k)) {
			req.Keys = append(req.Keys, k.Key)
			req.Unlock = append(req.Unlock, proto.BitLockerKey{KeyIDs: k.KeyIDs, Key: k.Key})
		}
	}
	j.data = func(share *proto.ISOSource) any { req.Share = share; return req }
	if err := s.runDriveJob(ctx, c.ID, j, driveRequest{}); err != nil {
		return err
	}
	i.Job = req.ID
	return nil
}

// testSettings opens a settings backup as a restore would.
func (s *Server) testSettings(x *Schedule, i *RunItem) error {
	begin := time.Now()
	err := func() error {
		root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, x.Storage))
		if err != nil {
			return err
		}
		defer root.Close()
		b, err := root.ReadFile(i.File)
		if err != nil {
			return fmt.Errorf("the backup can't be read: %w", err)
		}
		plain, err := openBackup(b)
		if errors.Is(err, errBackupPassword) {
			pass := ""
			if y := s.store.Get().schedule("t" + strings.TrimPrefix(i.Drive, "settings:")); y != nil {
				pass = y.Password
			}
			if pass == "" {
				return fmt.Errorf("%w: it has a password that this server does not know any more. Try it by hand", errSkipItem)
			}
			if b, err = json.Marshal(map[string]any{"password": pass, "backup": json.RawMessage(b)}); err == nil {
				plain, err = openBackup(b)
			}
			if errors.Is(err, errBackupPassword) {
				err = errors.New("the password of its schedule does not open it")
			}
		}
		if err != nil {
			return err
		}
		in, err := decodeState(plain)
		if err == nil {
			err = checkBackup(in)
		}
		if err != nil {
			return fmt.Errorf("this is not a usable backup: %w", err)
		}
		i.Bytes = uint64(len(b))
		i.Notes = []string{fmt.Sprintf("Opened and checked as for a restore. It knows %d clients", len(in.Clients))}
		return nil
	}()
	rec := &JobRecord{JobStatus: proto.JobStatus{Tests: []proto.TestResult{{ID: proto.CheckRestore, Name: "Open and check it", State: proto.JobPassed, Seconds: int64(time.Since(begin).Seconds())}}}}
	if err != nil {
		rec.Tests[0].State, rec.Tests[0].Detail = proto.JobFailed, strings.TrimPrefix(err.Error(), errSkipItem.Error()+": ")
	} else {
		rec.Tests[0].Detail = i.Notes[0]
	}
	s.saveBackupTest(x, i, rec, err)
	return err
}

func (s *Server) testPicture(id string) string {
	return filepath.Join(s.cfg.DataDir, "backuptests", id+".jpg")
}

// saveBackupTest keeps the outcome, and tells about it.
func (s *Server) saveBackupTest(x *Schedule, i *RunItem, rec *JobRecord, err error) {
	id := backupTestID(x.Storage, i.Drive)
	t := BackupTest{ID: id, Name: i.Name, Storage: x.Storage, File: i.File, At: time.Now().UTC(), State: proto.JobPassed}
	switch {
	case errors.Is(err, errSkipItem):
		t.State, t.Error = proto.JobSkipped, strings.TrimPrefix(err.Error(), errSkipItem.Error()+": ")
	case err != nil:
		t.State, t.Error = proto.JobFailed, err.Error()
	}
	i.Test = id
	restore := int64(0)
	if rec != nil {
		if i.Notes = nil; len(rec.Tests) > 0 {
			for _, y := range rec.Tests {
				t.Steps = append(t.Steps, TestedStep{y.Name, y.State, y.Detail, y.Seconds})
				if y.ID == proto.CheckRestore {
					restore = y.Seconds
				}
				if y.Detail != "" && y.State != proto.JobFailed {
					i.Notes = append(i.Notes, y.Detail)
				}
			}
		}
	}
	os.Remove(s.testPicture(id))
	if rec != nil && rec.ID != "" {
		t.Picture = s.fetchTestPicture(i.Client, rec.ID, id)
	}
	if l, lerr := s.testables(s.store.Get(), x.Storage); lerr == nil {
		if k := slices.IndexFunc(l, func(y testable) bool { return y.key == i.Drive }); k >= 0 && l[k].file == i.File {
			t.Made = l[k].made
		}
	}
	first := false // a failure that is new
	var gone []string
	s.store.Update(func(st *State) error {
		old := st.backupTest(id)
		if old != nil {
			t.LastGood, t.Times = old.LastGood, old.Times
			st.BackupTests = slices.DeleteFunc(st.BackupTests, func(y *BackupTest) bool { return y == old })
		}
		first = t.State == proto.JobFailed && (old == nil || old.State != proto.JobFailed)
		if t.State == proto.JobPassed {
			t.LastGood = t.At
			t.Times = append(slices.Clone(t.Times), TestTime{t.At, restore})
			t.Times = t.Times[max(0, len(t.Times)-maxTestTimes):]
		}
		st.BackupTests = append(st.BackupTests, &t) // so the oldest test is the first
		for len(st.BackupTests) > maxBackupTests {
			gone = append(gone, st.BackupTests[0].ID)
			st.BackupTests = st.BackupTests[1:]
		}
		if first && st.GLPI != nil {
			st.addLogTodo(&logTodo{Title: clip("Test of a backup failed: "+t.Name, 250), Text: paragraphs(t.text())})
		}
		return nil
	})
	for _, g := range gone {
		os.Remove(s.testPicture(g))
	}
	if first {
		s.kickMaintenance()
	}
	m := Moment{Kind: MomentMaintenance, Level: levelGood, Text: "The backup of " + t.Name + " passed its test", Detail: t.text(), Source: "backuptest:" + id}
	switch t.State {
	case proto.JobFailed:
		m.Level, m.Text = levelBad, "The backup of "+t.Name+" failed its test"
	case proto.JobSkipped:
		m.Level, m.Text = "", "The backup of "+t.Name+" could not be tested"
	}
	s.timeline.add(m)
}

// text is the result for people.
func (t *BackupTest) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Backup: %s\nFile: %s", t.Name, t.File)
	for _, x := range t.Steps {
		word := map[string]string{proto.JobPassed: "OK", proto.JobFailed: "Failed", proto.JobSkipped: "Skipped"}[x.State]
		if word == "" {
			continue
		}
		fmt.Fprintf(&b, "\n%s: %s", x.Name, word)
		if x.Seconds > 0 {
			fmt.Fprintf(&b, " after %s", plainSeconds(x.Seconds))
		}
		if x.Detail != "" {
			b.WriteString(". " + x.Detail)
		}
	}
	if t.Error != "" && !slices.ContainsFunc(t.Steps, func(x TestedStep) bool { return x.Detail == t.Error }) {
		b.WriteString("\nProblem: " + t.Error)
	}
	return b.String()
}

func plainSeconds(n int64) string {
	if n < 120 {
		return fmt.Sprintf("%d seconds", n)
	}
	return fmt.Sprintf("%d minutes", (n+30)/60)
}

func (s *Server) fetchTestPicture(client int, job, id string) bool {
	a := s.hub.get(client)
	if a == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	b, err := a.ask(ctx, proto.CmdTestPicture, job)
	var p proto.ScreenPicture
	if err != nil || json.Unmarshal(b, &p) != nil || len(p.JPEG) == 0 {
		return false
	}
	file := s.testPicture(id)
	return os.MkdirAll(filepath.Dir(file), 0o700) == nil && writeAtomic(file, p.JPEG, 0o600) == nil
}

// backupTestsView leaves out those of storages that are gone.
func (s *State) backupTestsView() []*BackupTest {
	out := []*BackupTest{}
	for _, t := range s.BackupTests {
		if s.storage(t.Storage) != nil {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) backupTestRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/backup-tests/{id}/picture", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		t := s.store.Get().backupTest(id)
		if !backupTestRE.MatchString(id) || t == nil || !t.Picture {
			httpError(w, http.StatusNotFound, errors.New("there is no picture"))
			return
		}
		b, err := os.ReadFile(s.testPicture(id))
		if err != nil {
			httpError(w, http.StatusNotFound, errors.New("there is no picture"))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(b)
	})
}
