// Package logfile is a log file that cannot fill the disk: when it is full it is kept as <file>.old, replacing the one
// before. Only the user can read it.
package logfile

import (
	"os"
	"sync"
)

const maxBytes = 1 << 20

// File is a log file that is safe for concurrent use.
type File struct {
	path string
	max  int64

	mu   sync.Mutex
	file *os.File
	size int64
}

// Open opens the log at path, appending to what is there.
func Open(path string) (*File, error) {
	f := &File{path: path, max: maxBytes}
	return f, f.open()
}

func (f *File) open() error {
	file, err := os.OpenFile(f.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fi, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	f.file, f.size = file, fi.Size()
	return nil
}

// Write appends a line.
func (f *File) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file != nil && f.size+int64(len(b)) > f.max && f.size > 0 {
		_ = f.file.Close()
		f.file = nil
		if err := os.Rename(f.path, f.path+".old"); err != nil {
			_ = os.Remove(f.path)
		}
	}
	if f.file == nil {
		if err := f.open(); err != nil {
			return 0, err
		}
	}
	n, err := f.file.Write(b)
	f.size += int64(n)
	return n, err
}

// Close closes the file.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil {
		return nil
	}
	err := f.file.Close()
	f.file = nil
	return err
}
