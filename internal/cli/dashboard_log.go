package cli

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

// dashboardLogMaxBytes caps one dashboard.log so idle-notification chatter
// from a long-lived dashboard cannot fill the disk. Crossing the cap
// truncates and continues.
const dashboardLogMaxBytes = 1 << 20

// logger builds the slog logger shared by the embedded server and the
// notification watcher. On the dashboard it writes warnings and errors to the
// file from silenceDashboardLogs; everywhere else it writes to stderr at the
// default info level, which is what op serve shows.
func (r *runner) logger() *slog.Logger {
	level := slog.LevelInfo
	if r.logOutput != nil {
		level = slog.LevelWarn
	}
	return slog.New(slog.NewTextHandler(r.logWriter(), &slog.HandlerOptions{Level: level}))
}

func (r *runner) logWriter() io.Writer {
	if r.logOutput != nil {
		return r.logOutput
	}
	if r.options.Stderr != nil {
		return r.options.Stderr
	}
	return os.Stderr
}

// silenceDashboardLogs points background logs at dashboard.log. The returned
// function drops that redirect and closes the file; call it only after the
// goroutines that log have been canceled. If the file cannot be opened, logs
// are discarded rather than written to the terminal.
func (r *runner) silenceDashboardLogs() func() {
	writer, err := r.openDashboardLog()
	if err != nil {
		r.logOutput = io.Discard
		return func() { r.logOutput = nil }
	}
	r.logOutput = writer
	return func() {
		r.logOutput = nil
		_ = writer.Close()
	}
}

func (r *runner) openDashboardLog() (*cappedLog, error) {
	dir := runtimeDir(r.options.LookupEnv)
	if dir == "" {
		return nil, os.ErrNotExist
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, "dashboard.log"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &cappedLog{file: file, size: info.Size(), max: dashboardLogMaxBytes}, nil
}

// cappedLog is an append-only log that truncates itself once it passes max.
// Close and Write can overlap: a write that loses the race is discarded.
type cappedLog struct {
	mu   sync.Mutex
	file *os.File
	size int64
	max  int64
}

func (c *cappedLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file == nil {
		return len(p), nil
	}
	if c.max > 0 && c.size > 0 && c.size+int64(len(p)) > c.max {
		if err := c.file.Truncate(0); err != nil {
			return 0, err
		}
		// O_APPEND ignores the offset, but after a truncate the end is zero,
		// so the next write starts the file over.
		if _, err := c.file.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		c.size = 0
	}
	n, err := c.file.Write(p)
	c.size += int64(n)
	return n, err
}

func (c *cappedLog) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file == nil {
		return nil
	}
	err := c.file.Close()
	c.file = nil
	return err
}
