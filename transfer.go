package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/pkg/sftp"
)

// A request names the exact destination, including the final file or directory name.
type transferRequest struct {
	Direction string `json:"direction"`
	Local     string `json:"local"`
	Remote    string `json:"remote"`
}

func (r transferRequest) validate() error {
	if r.Direction != "upload" && r.Direction != "download" {
		return errors.New("invalid direction")
	}
	if !filepath.IsAbs(r.Local) || !path.IsAbs(r.Remote) || strings.ContainsAny(r.Local+r.Remote, "\x00") {
		return errors.New("expected absolute local and remote paths")
	}
	if filepath.Clean(r.Local) != r.Local || path.Clean(r.Remote) != r.Remote || path.Base(r.Remote) == "/" || filepath.Dir(r.Local) == r.Local {
		return errors.New("expected clean, non-root paths")
	}
	return nil
}

type transferEngine struct {
	client   *sftp.Client
	progress *transferChannel
	legacy   bool
}

var errCancelled = errors.New("cancelled")

// Walk once for the size and once for the data, without retaining a tree of file handles.
func (e transferEngine) walk(r transferRequest, scan bool) (uint64, error) {
	if e.progress.isCancelled() {
		return 0, errCancelled
	}
	upload := r.Direction == "upload"
	var info os.FileInfo
	var err error
	if upload {
		info, err = os.Lstat(r.Local)
	} else {
		info, err = e.client.Lstat(r.Remote)
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("unsupported source type: %s", info.Name())
		}
		size := uint64(info.Size())
		if scan {
			return size, nil
		}
		return size, e.copyFile(r, size)
	}
	if !scan {
		if e.progress.isCancelled() {
			return 0, errCancelled
		}
		if upload {
			if e.legacy {
				err = e.client.MkdirAll(r.Remote)
			} else {
				err = e.client.Mkdir(r.Remote)
			}
		} else if e.legacy {
			err = os.MkdirAll(r.Local, 0755)
		} else {
			err = os.Mkdir(r.Local, 0755)
		}
		if err != nil {
			return 0, err
		}
	}
	var total uint64
	visit := func(name string) error {
		if name == "." || name == ".." || !filepath.IsLocal(name) || filepath.Base(name) != name || strings.Contains(name, "/") {
			return fmt.Errorf("invalid child name %q", name)
		}
		child := transferRequest{r.Direction, filepath.Join(r.Local, name), path.Join(r.Remote, name)}
		size, err := e.walk(child, scan)
		total += size
		return err
	}
	if upload {
		entries, err := os.ReadDir(r.Local)
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			if err := visit(entry.Name()); err != nil {
				return 0, err
			}
		}
	} else {
		entries, err := e.client.ReadDir(r.Remote)
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			if err := visit(entry.Name()); err != nil {
				return 0, err
			}
		}
	}
	return total, nil
}

func (e transferEngine) copyFile(r transferRequest, size uint64) (err error) {
	if e.progress.isCancelled() {
		return errCancelled
	}
	var src io.ReadCloser
	var dst io.WriteCloser
	upload := r.Direction == "upload"
	if upload {
		e.progress.startFile(r.Local, size)
		src, err = os.Open(r.Local)
	} else {
		e.progress.startFile(r.Remote, size)
		src, err = e.client.Open(r.Remote)
	}
	if err != nil {
		return err
	}
	defer src.Close()
	if e.progress.isCancelled() {
		return errCancelled
	}
	flags := os.O_WRONLY | os.O_CREATE
	if e.legacy {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_EXCL
	}
	if upload {
		dst, err = e.client.OpenFile(r.Remote, flags)
	} else {
		dst, err = os.OpenFile(r.Local, flags, 0666)
	}
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := dst.Close(); err == nil {
			err = closeErr
		}
		if err != nil && !e.legacy {
			// Only the exclusive creator may clean up a partial file.
			if upload {
				_ = e.client.Remove(r.Remote)
			} else {
				_ = os.Remove(r.Local)
			}
		}
	}()
	buf := make([]byte, 64*1024)
	for {
		if e.progress.isCancelled() {
			return errCancelled
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if e.progress.isCancelled() {
				return errCancelled
			}
			written, writeErr := dst.Write(buf[:n])
			e.progress.addTransferred(uint64(written))
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (e transferEngine) run(r transferRequest) error {
	total, err := e.walk(r, true)
	if err != nil {
		return err
	}
	if e.progress.isCancelled() {
		return errCancelled
	}
	e.progress.startTransfer(total)
	if e.legacy {
		if r.Direction == "upload" {
			err = e.client.MkdirAll(path.Dir(r.Remote))
		} else {
			err = os.MkdirAll(filepath.Dir(r.Local), 0755)
		}
		if err != nil {
			return err
		}
	}
	_, err = e.walk(r, false)
	return err
}
