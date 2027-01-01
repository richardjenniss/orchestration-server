package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// copyFile copies a file and then reads the copy back from the drive, so that
// a failing drive is noticed now and not at the next start. progress gets the
// number of bytes that were written or read since the last call; in total that
// is twice the size of the file.
func copyFile(ctx context.Context, from, to string, progress func(int64)) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	want := sha256.New()
	if err := pump(ctx, io.MultiWriter(out, want), in, progress); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	unix.Fadvise(int(out.Fd()), 0, 0, unix.FADV_DONTNEED) // so that it is really read from the drive
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	got := sha256.New()
	if err := pump(ctx, got, out, progress); err != nil {
		return err
	}
	if !bytes.Equal(want.Sum(nil), got.Sum(nil)) {
		return fmt.Errorf("%s was not written correctly. The drive may be failing", filepath.Base(to))
	}
	return out.Close()
}

func pump(ctx context.Context, w io.Writer, r io.Reader, progress func(int64)) error {
	buf := make([]byte, 4<<20)
	for {
		if err := ctx.Err(); err != nil {
			return errors.New("canceled")
		}
		n, err := r.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			progress(int64(n))
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// copySystem copies a version of the server. sys has its systemFiles, client
// its clientFiles. percent gets values from 0 to 100.
func copySystem(ctx context.Context, sys, client, to string, percent func(float64)) error {
	if err := os.MkdirAll(filepath.Join(to, "client"), 0o755); err != nil {
		return err
	}
	type pair struct{ from, to string }
	var l []pair
	for _, f := range systemFiles {
		l = append(l, pair{filepath.Join(sys, f), filepath.Join(to, f)})
	}
	for _, f := range clientFiles {
		l = append(l, pair{filepath.Join(client, f), filepath.Join(to, "client", f)})
	}
	var total, done int64
	for _, x := range l {
		fi, err := os.Stat(x.from)
		if err != nil {
			return fmt.Errorf("the system is incomplete: %w", err)
		}
		total += 2 * fi.Size()
	}
	for _, x := range l {
		if err := copyFile(ctx, x.from, x.to, func(n int64) {
			done += n
			percent(float64(done) / float64(total) * 100)
		}); err != nil {
			return err
		}
	}
	for _, d := range []string{filepath.Join(to, "client"), to, filepath.Dir(to)} {
		if f, err := os.Open(d); err == nil {
			f.Sync()
			f.Close()
		}
	}
	return nil
}
