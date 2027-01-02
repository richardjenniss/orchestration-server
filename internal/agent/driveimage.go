package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
)

const driveImageUsage = `drive-image copies a drive partition by partition with partclone.

  drive-image save [-level N] [-skip 2,3] DRIVE FOLDER
  drive-image restore FOLDER DRIVE
  drive-image check FOLDER

  -level N    zstd compression from 1 (fast) to 19 (small), 0 for none
  -skip 2,3   numbers of partitions whose content is left out`

// DriveImage is the program that the standard partclone commands call.
func DriveImage(args []string) error {
	usage := errors.New(driveImageUsage)
	if len(args) == 0 {
		return usage
	}
	f := flag.NewFlagSet("drive-image", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	level, skip := f.Int("level", 3, ""), f.String("skip", "", "")
	if err := f.Parse(args[1:]); err != nil || f.NArg() != 2 && !(args[0] == "check" && f.NArg() == 1) || *level < 0 || *level > 19 {
		return usage
	}
	switch args[0] {
	case "save":
		no := map[int]bool{}
		for _, s := range strings.FieldsFunc(*skip, func(r rune) bool { return r == ',' }) {
			n, err := strconv.Atoi(s)
			if err != nil {
				return usage
			}
			no[n] = true
		}
		return saveDrive(f.Arg(0), f.Arg(1), *level, no)
	case "check":
		if f.NArg() == 1 {
			return checkImage(f.Arg(0))
		}
	case "restore":
		return restoreDrive(f.Arg(0), f.Arg(1))
	}
	return usage
}

// Files in a backup folder, besides image.InfoFile and the partitions.
const (
	tableFile = "partitions.sfdisk"
	startFile = "start.bin" // the boot code before the first partition
	maxStart  = 1 << 20
)

// partcloneFor names the partclone program for a file system that lsblk found.
var partcloneFor = map[string]string{"ext2": "ext2", "ext3": "ext3", "ext4": "ext4", "vfat": "vfat", "exfat": "exfat",
	"ntfs": "ntfs", "btrfs": "btrfs", "xfs": "xfs", "f2fs": "f2fs", "hfsplus": "hfsplus"}

type savePart struct {
	image.Part
	dev  string
	used uint64 // bytes that have to be read
}

type imageBlk struct {
	Name     string      `json:"name"`
	FSType   string      `json:"fstype"`
	Label    string      `json:"label"`
	UUID     string      `json:"uuid"`
	PartType string      `json:"parttype"`
	Number   json.Number `json:"partn"`
	Size     uint64      `json:"size"`
	Children []imageBlk  `json:"children"`
}

func imageBlocks(dev string) (*imageBlk, error) {
	out, err := exec.Command("lsblk", "-J", "-b", "-o", "NAME,FSTYPE,LABEL,UUID,PARTTYPE,PARTN,SIZE", dev).Output()
	if err != nil {
		return nil, fmt.Errorf("%s can't be read", dev)
	}
	var d struct {
		Blockdevices []imageBlk `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &d); err != nil || len(d.Blockdevices) != 1 {
		return nil, fmt.Errorf("the partitions of %s can't be read", dev)
	}
	return &d.Blockdevices[0], nil
}

func saveDrive(path, dir string, level int, skip map[int]bool) error {
	info := image.Info{Method: image.Partclone, Made: time.Now()}
	if err := describe(path, &info); err != nil {
		return err
	}
	dev, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	disk, err := imageBlocks(dev)
	if err != nil {
		return err
	}
	blks := disk.Children
	if len(blks) == 0 {
		if disk.FSType == "" {
			return errors.New("partclone found no partitions on this drive. Choose qemu-img or dd, which copy the whole drive")
		}
		blks = []imageBlk{*disk}
		blks[0].Number = "0"
		info.Layout = image.Layout{}
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if len(disk.Children) > 0 {
		if err := saveTable(dev, dir); err != nil {
			return err
		}
	}

	fmt.Println("Looking at the partitions")
	var parts []savePart
	for _, b := range blks {
		n, _ := strconv.Atoi(b.Number.String())
		p := savePart{dev: "/dev/" + b.Name, Part: image.Part{Number: n, FS: b.FSType, Label: b.Label, UUID: b.UUID, Bytes: b.Size}}
		p.plan(b.PartType, skip[n])
		if p.How != "" {
			parts = append(parts, p)
		}
	}
	var total, done uint64
	for _, p := range parts {
		total += p.used
	}
	for i := range parts {
		p := &parts[i]
		say := fmt.Sprintf("Partition %d (%s): %s", p.Number, orUnknown(p.FS), map[string]string{image.HowPartclone: "copying the used part",
			image.HowFull: "copying all of it", image.HowSwap: "swap, made anew when restored", image.HowSkipped: "skipped"}[p.How])
		if p.Note != "" {
			say += ", because " + p.Note
		}
		fmt.Println(say)
		if p.How == image.HowPartclone || p.How == image.HowFull {
			p.File = fmt.Sprintf("part-%d.%s", p.Number, map[string]string{image.HowPartclone: "partclone", image.HowFull: "raw"}[p.How]) // not .img, which would look like a backup by itself
			if level > 0 {
				p.File += ".zst"
			}
			pr := newProgress(p.Number, done, p.used, total)
			if p.Stream, p.Sum, err = p.save(filepath.Join(dir, p.File), level, pr); err != nil {
				return fmt.Errorf("partition %d: %w", p.Number, err)
			}
			done += p.used
		}
		info.Parts = append(info.Parts, p.Part)
	}
	fmt.Println("Done (100/100%)")
	// Last, because a folder with this file counts as finished.
	return info.Write(filepath.Join(dir, image.InfoFile))
}

func orUnknown(s string) string {
	if s == "" {
		return "no known file system"
	}
	return s
}

// plan decides how a partition is copied. How stays empty for a container of
// logical partitions, which the partition table describes completely.
func (p *savePart) plan(partType string, skip bool) {
	switch strings.ToLower(partType) {
	case "0x5", "0xf", "0x85":
		return
	}
	prog := partcloneFor[p.FS]
	switch {
	case skip:
		p.How = image.HowSkipped
	case p.FS == "swap":
		p.How = image.HowSwap
	case prog != "":
		used, err := usedBytes(prog, p.dev)
		if err == nil {
			p.How, p.used = image.HowPartclone, used
			return
		}
		p.How, p.used, p.Note = image.HowFull, p.Bytes, "partclone can't read it: "+err.Error()
	case p.FS == "BitLocker" || p.FS == "crypto_LUKS":
		p.How, p.used, p.Note = image.HowFull, p.Bytes, "it is encrypted"
	default:
		p.How, p.used = image.HowFull, p.Bytes
	}
}

var (
	usedRE  = regexp.MustCompile(`Space in use:.*= (\d+) Blocks`)
	blockRE = regexp.MustCompile(`Block size:\s+(\d+) Byte`)
)

// usedBytes asks partclone how much of a file system is in use. That also
// shows whether partclone can read it.
func usedBytes(prog, dev string) (uint64, error) {
	name := "partclone." + prog
	if _, err := exec.LookPath(name); err != nil {
		return 0, errors.New("it doesn't know this file system")
	}
	tmp, err := os.MkdirTemp("", "drive-image-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tmp)
	// The map of the used blocks. Making it does not read the data.
	out, err := exec.Command(name, "-D", "-s", dev, "-o", tmp+"/map", "-L", tmp+"/log").CombinedOutput()
	if err != nil {
		return 0, errors.New(partcloneError(out))
	}
	u, b := usedRE.FindSubmatch(out), blockRE.FindSubmatch(out)
	if u == nil || b == nil {
		return 0, errors.New("its answer was not understood")
	}
	n, _ := strconv.ParseUint(string(u[1]), 10, 64)
	s, _ := strconv.ParseUint(string(b[1]), 10, 64)
	return n * s, nil
}

// partcloneError picks the line that tells what went wrong.
func partcloneError(out []byte) string {
	last := "it failed"
	splitLines(bytes.NewReader(out), func(l string) {
		l = strings.TrimSpace(strings.TrimSuffix(l, "\r"))
		x := strings.ToLower(l)
		if l == "" || strings.HasPrefix(x, "partclone fail") || strings.HasPrefix(x, "error exit") || strings.HasPrefix(x, "elapsed") || strings.HasPrefix(x, "current block") {
			return
		}
		last = l
	})
	return strings.TrimRight(last, ".!")
}

func saveTable(dev, dir string) error {
	out, err := exec.Command("sfdisk", "--dump", dev).Output()
	if err != nil {
		return errors.New("the partition table can't be read")
	}
	if err := os.WriteFile(filepath.Join(dir, tableFile), out, 0o644); err != nil {
		return err
	}
	n := firstPartition(string(out)) * uint64(max(sectorSize(dev), 512))
	b := make([]byte, min(n, maxStart))
	f, err := os.Open(dev)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.ReadFull(f, b); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, startFile), b, 0o644)
}

var startRE = regexp.MustCompile(`(?m)^/dev/\S+ : start=\s*(\d+)`)

// firstPartition is the sector where the first partition starts.
func firstPartition(dump string) uint64 {
	first := uint64(0)
	for _, m := range startRE.FindAllStringSubmatch(dump, -1) {
		if n, _ := strconv.ParseUint(m[1], 10, 64); n > 0 && (first == 0 || n < first) {
			first = n
		}
	}
	return first
}

// newTable makes a dump fit a drive that may be larger: without the last usable
// sector, sfdisk works it out itself.
func newTable(dump string) string {
	var out []string
	for _, l := range strings.Split(dump, "\n") {
		if !strings.HasPrefix(l, "last-lba:") && !strings.HasPrefix(l, "device:") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// progress prints how far the whole drive is, in the way that qemu-img does.
type progress struct {
	part               int
	done, bytes, total uint64 // before this partition, in it, all together
	size, n            uint64 // of this partition's data stream
	at                 time.Time
}

func newProgress(part int, done, bytes, total uint64) *progress {
	return &progress{part: part, done: done, bytes: bytes, total: total, size: bytes}
}

func (p *progress) Write(b []byte) (int, error) {
	p.n += uint64(len(b))
	if time.Since(p.at) > 500*time.Millisecond {
		p.at = time.Now()
		f := 1.0
		if p.size > 0 {
			f = min(1, float64(p.n)/float64(p.size))
		}
		if p.total > 0 {
			fmt.Printf("Partition %d (%.2f/100%%)\r", p.part, (float64(p.done)+f*float64(p.bytes))/float64(p.total)*100)
		}
	}
	return len(b), nil
}

// save writes one partition and returns the uncompressed length.
func (p *savePart) save(file string, level int, pr *progress) (n uint64, sum string, err error) {
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, "", err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	var w io.WriteCloser = out
	finish := func() error { return nil }
	if level > 0 {
		z := exec.Command("zstd", "-q", "-c", "-T0", "-"+strconv.Itoa(level))
		var msg bytes.Buffer
		z.Stdout, z.Stderr = out, &msg
		if w, err = z.StdinPipe(); err != nil {
			return 0, "", err
		}
		if err := z.Start(); err != nil {
			return 0, "", err
		}
		finish = func() error {
			w.Close()
			if err := z.Wait(); err != nil {
				return fmt.Errorf("zstd: %s", strings.TrimSpace(msg.String()))
			}
			return nil
		}
	}
	var in io.Reader
	wait := func() error { return nil }
	if p.How == image.HowFull {
		f, err := os.Open(p.dev)
		if err != nil {
			finish()
			return 0, "", err
		}
		defer f.Close()
		in = f
	} else {
		c := exec.Command("partclone."+partcloneFor[p.FS], "-c", "-s", p.dev, "-o", "-", "-L", "/dev/null", "-B", "-f", "10")
		var msg lastBytes
		c.Stderr = &msg
		r, err := c.StdoutPipe()
		if err == nil {
			err = c.Start()
		}
		if err != nil {
			finish()
			return 0, "", err
		}
		in = r
		wait = func() error {
			r.Close()
			if c.Wait() != nil {
				return errors.New(partcloneError(msg.b))
			}
			return nil
		}
	}
	hash := sha256.New()
	m, cerr := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(w, hash, pr)}, struct{ io.Reader }{in}, make([]byte, 1<<20))
	// The end of the chain knows best why it broke.
	if err := finish(); err != nil {
		wait()
		return 0, "", err
	}
	if err := wait(); err != nil && cerr == nil {
		return 0, "", err
	}
	if cerr != nil {
		return 0, "", cerr
	}
	return uint64(m), hex.EncodeToString(hash.Sum(nil)), out.Sync()
}

// lastBytes keeps the end of a program's messages.
type lastBytes struct{ b []byte }

func (l *lastBytes) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > 16<<10 {
		l.b = append([]byte{}, l.b[len(l.b)-8<<10:]...)
	}
	return len(p), nil
}

// checkImage reads a backup folder and compares it with its checksums.
func checkImage(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, image.InfoFile))
	var info image.Info
	if err != nil || json.Unmarshal(b, &info) != nil || info.Method != image.Partclone {
		return errors.New("this folder is not a finished backup")
	}
	var total, done uint64
	for _, p := range info.Parts {
		total += p.Stream
	}
	for _, p := range info.Parts {
		if p.File == "" {
			continue
		}
		if p.File != filepath.Base(p.File) {
			return errors.New("the backup's description is damaged")
		}
		hash := sha256.New()
		in, wait, err := openPart(filepath.Join(dir, p.File))
		if err != nil {
			return err
		}
		n, cerr := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(hash, newProgress(p.Number, done, p.Stream, total))}, struct{ io.Reader }{in}, make([]byte, 1<<20))
		if err := errors.Join(wait(), cerr); err != nil {
			return fmt.Errorf("partition %d: %w", p.Number, err)
		}
		if uint64(n) != p.Stream || p.Sum != "" && p.Sum != hex.EncodeToString(hash.Sum(nil)) {
			return fmt.Errorf("partition %d: the backup file is damaged", p.Number)
		}
		done += p.Stream
	}
	fmt.Println("Done (100/100%)")
	return nil
}

func restoreDrive(dir, path string) error {
	b, err := os.ReadFile(filepath.Join(dir, image.InfoFile))
	if err != nil {
		return errors.New("this folder is not a finished backup")
	}
	var info image.Info
	if err := json.Unmarshal(b, &info); err != nil || info.Format != 1 || info.Method != image.Partclone {
		return errors.New("this backup can't be read by this version")
	}
	dev, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	var now image.Info
	if err := describe(dev, &now); err != nil {
		return err
	}
	if err := fits(info, now.DriveBytes, now.SectorBytes); err != nil {
		return err
	}
	if err := checkFree(context.Background(), dev); err != nil {
		return err
	}
	// Everything that is needed must be there before the drive is erased.
	var total, done uint64
	for _, p := range info.Parts {
		if p.File == "" {
			continue
		}
		if p.File != filepath.Base(p.File) {
			return errors.New("the backup's description is damaged")
		}
		if _, err := os.Stat(filepath.Join(dir, p.File)); err != nil {
			return fmt.Errorf("the backup is incomplete: %s is missing", p.File)
		}
		total += p.Stream
	}
	whole := len(info.Parts) == 1 && info.Parts[0].Number == 0

	fmt.Println("Writing the partition table")
	if whole {
		if err := run(context.Background(), "wipefs", "-a", "-f", dev); err != nil {
			return err
		}
	} else if err := restoreTable(dir, dev, info.Table); err != nil {
		return err
	}
	for _, p := range info.Parts {
		to := dev
		if !whole {
			if to, err = partitionDevice(dev, p.Number); err != nil {
				return err
			}
		}
		switch p.How {
		case image.HowSwap:
			fmt.Printf("Partition %d: making swap\n", p.Number)
			args := []string{"-f"}
			if p.UUID != "" {
				args = append(args, "-U", p.UUID)
			}
			if p.Label != "" {
				args = append(args, "-L", p.Label)
			}
			if err := run(context.Background(), "mkswap", append(args, to)...); err != nil {
				return err
			}
		case image.HowPartclone, image.HowFull:
			fmt.Printf("Partition %d (%s)\n", p.Number, orUnknown(p.FS))
			if err := restorePart(p, filepath.Join(dir, p.File), to, newProgress(p.Number, done, p.Stream, total)); err != nil {
				return fmt.Errorf("partition %d: %w", p.Number, err)
			}
			done += p.Stream
		}
	}
	if err := syncDrive(dev); err != nil {
		return err
	}
	fmt.Println("Done (100/100%)")
	return nil
}

func restoreTable(dir, dev, table string) error {
	dump, err := os.ReadFile(filepath.Join(dir, tableFile))
	if err != nil {
		return errors.New("the backup is incomplete: the partition table is missing")
	}
	start, err := os.ReadFile(filepath.Join(dir, startFile))
	if err != nil || len(start) < 512 {
		return errors.New("the backup is incomplete: the boot code is missing")
	}
	c := exec.Command("sfdisk", "--quiet", "--wipe", "always", "--wipe-partitions", "always", dev)
	c.Stdin = strings.NewReader(newTable(string(dump)))
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("the partition table could not be written: %s", strings.TrimSpace(string(out)))
	}
	f, err := os.OpenFile(dev, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	// The table itself is new, so only the code around it is copied.
	if _, err := f.WriteAt(start[:440], 0); err != nil {
		return err
	}
	if table != "gpt" {
		if _, err := f.WriteAt(start[512:], 512); err != nil {
			return err
		}
	}
	return f.Sync()
}

// partitionDevice waits until Linux shows a new partition.
func partitionDevice(dev string, number int) (string, error) {
	name := dev + strconv.Itoa(number)
	if c := dev[len(dev)-1]; c >= '0' && c <= '9' {
		name = dev + "p" + strconv.Itoa(number)
	}
	run(context.Background(), "udevadm", "settle")
	for i := 0; i < 50; i++ {
		if fi, err := os.Stat(name); err == nil && fi.Mode()&os.ModeDevice != 0 {
			return name, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "", fmt.Errorf("the new partition %d did not appear", number)
}

func restorePart(p image.Part, file, dev string, pr *progress) error {
	in, wait, err := openPart(file)
	if err != nil {
		return err
	}
	var w io.WriteCloser
	finish := func() error { return nil }
	if p.How == image.HowFull {
		out, err := os.OpenFile(dev, os.O_WRONLY, 0)
		if err != nil {
			wait()
			return err
		}
		w, finish = out, func() error {
			err := out.Sync()
			out.Close()
			return err
		}
	} else {
		c := exec.Command("partclone.restore", "-s", "-", "-o", dev, "-L", "/dev/null", "-B", "-f", "10")
		var msg lastBytes
		c.Stdout, c.Stderr = &msg, &msg
		if w, err = c.StdinPipe(); err == nil {
			err = c.Start()
		}
		if err != nil {
			wait()
			return err
		}
		finish = func() error {
			w.Close()
			if c.Wait() != nil {
				return errors.New(partcloneError(msg.b))
			}
			return nil
		}
	}
	n, cerr := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(w, pr)}, struct{ io.Reader }{in}, make([]byte, 1<<20))
	if cerr == nil && uint64(n) != p.Stream {
		cerr = errors.New("the backup file is damaged: its length is wrong")
	}
	werr := wait()
	if err := finish(); err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	return werr
}

// openPart reads a partition's file without its compression. wait ends that and
// says whether the file was whole.
func openPart(file string) (in io.Reader, wait func() error, err error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, err
	}
	if !strings.HasSuffix(file, ".zst") {
		return f, f.Close, nil
	}
	z := exec.Command("zstd", "-q", "-d", "-c")
	var msg bytes.Buffer
	z.Stdin, z.Stderr = f, &msg
	r, err := z.StdoutPipe()
	if err == nil {
		err = z.Start()
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return r, func() error {
		defer f.Close()
		r.Close()
		if z.Wait() != nil {
			return fmt.Errorf("the backup file is damaged: %s", strings.TrimSpace(msg.String()))
		}
		return nil
	}, nil
}
