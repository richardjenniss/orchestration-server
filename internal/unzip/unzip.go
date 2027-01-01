// Package unzip unpacks the files that the server packs for its agents.
package unzip

import (
	"archive/zip"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// ErrRoom means that the files are larger than what was allowed.
var ErrRoom = errors.New("the files in the zip file are too large")

// File unpacks a zip file into a folder.
func File(file, dir string, room int64) error {
	z, err := zip.OpenReader(file)
	if err != nil {
		return err
	}
	defer z.Close()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir) // names in the file can't lead out of it
	if err != nil {
		return err
	}
	defer root.Close()
	for _, x := range z.File {
		if room -= int64(x.UncompressedSize64); room < 0 {
			return ErrRoom
		}
		if !x.Mode().IsRegular() {
			continue
		}
		if err := root.MkdirAll(filepath.Dir(x.Name), 0o700); err != nil {
			return err
		}
		if err := func() error {
			r, err := x.Open()
			if err != nil {
				return err
			}
			defer r.Close()
			w, err := root.Create(x.Name)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, r)
			return errors.Join(err, w.Close())
		}(); err != nil {
			return err
		}
	}
	return nil
}
