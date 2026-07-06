// Package logging provides module/date sharded file loggers.
package logging

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Factory owns module/date sharded log writers.
type Factory struct {
	dir string
	now func() time.Time

	mu    sync.Mutex
	files map[string]*os.File
}

// NewFactory creates a new log factory rooted at the given directory.
func NewFactory(dir string) *Factory {
	return &Factory{
		dir:   dir,
		now:   time.Now,
		files: make(map[string]*os.File),
	}
}

// Logger returns a module-specific logger that writes to stdout and a dated shard file.
func (f *Factory) Logger(module string) (*log.Logger, func(), error) {
	if f == nil || f.dir == "" {
		return log.New(os.Stdout, "", log.LstdFlags), func() {}, nil
	}
	writer, err := f.writer(module)
	if err != nil {
		return nil, nil, err
	}
	return log.New(io.MultiWriter(os.Stdout, writer), "", log.LstdFlags), func() {}, nil
}

// Close releases all open shard files.
func (f *Factory) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var firstErr error
	for key, file := range f.files {
		if err := file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(f.files, key)
	}
	return firstErr
}

func (f *Factory) writer(module string) (io.Writer, error) {
	date := f.now().UTC().Format("2006-01-02")
	key := module + "\x00" + date
	f.mu.Lock()
	defer f.mu.Unlock()
	if existing := f.files[key]; existing != nil {
		return existing, nil
	}
	dir := filepath.Join(f.dir, module)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, date+".log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	f.files[key] = file
	return file, nil
}
