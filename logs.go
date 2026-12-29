package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func parseMaxLogBytes() (int64, error) {
	raw := os.Getenv("MAX_LOG_BYTES")
	if raw == "" {
		return 1024 * 1024, nil
	}

	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	if value <= 0 {
		return 0, fmt.Errorf("must be greater than 0")
	}
	return value, nil
}

func unsharedFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func prepareLogs(configs []serviceConfig) error {
	// Preflight the catalog before rotating any session. Never follow a
	// symlink or change permissions on an unrelated hard-linked file.
	for _, cfg := range configs {
		for _, path := range []string{cfg.LogFile, cfg.LogFile + ".previous"} {
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("inspect %s log: %w", cfg.Key, err)
			}
			if !unsharedFile(info) {
				return fmt.Errorf("prepare %s log: %s must be a regular unshared file", cfg.Key, path)
			}
		}
	}
	for _, cfg := range configs {
		info, err := os.Lstat(cfg.LogFile)
		if err == nil && info.Size() > 0 {
			previous := cfg.LogFile + ".previous"
			if err := os.Rename(cfg.LogFile, previous); err != nil {
				return fmt.Errorf("rotate %s log: %w", cfg.Key, err)
			}
			if err := os.Chmod(previous, 0600); err != nil {
				return fmt.Errorf("secure previous %s log: %w", cfg.Key, err)
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		file, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return fmt.Errorf("create %s log: %w", cfg.Key, err)
		}
		if err := errors.Join(file.Chmod(0600), file.Close()); err != nil {
			return fmt.Errorf("secure %s log: %w", cfg.Key, err)
		}
	}
	return nil
}

// Bound display memory even when a process writes a huge unterminated line.
const maxTailBytes = 256 << 10

func readLogTail(path string, maxLines int) string {
	if maxLines <= 0 {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		return "failed to read log: " + err.Error()
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "failed to read log: " + err.Error()
	}

	const chunkSize int64 = 32 * 1024
	position := info.Size()
	chunks := make([][]byte, 0, 4)
	newlines := 0
	for position > 0 && newlines <= maxLines && len(chunks) < maxTailBytes/int(chunkSize) {
		size := min(chunkSize, position)
		position -= size
		chunk := make([]byte, size)
		n, err := file.ReadAt(chunk, position)
		if err != nil && !errors.Is(err, io.EOF) {
			return "failed to read log: " + err.Error()
		}
		chunk = chunk[:n]
		newlines += bytes.Count(chunk, []byte{'\n'})
		chunks = append(chunks, chunk)
	}

	raw := make([]byte, 0, info.Size()-position)
	for i := len(chunks) - 1; i >= 0; i-- {
		raw = append(raw, chunks[i]...)
	}

	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}

	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

// cappedLogWriter receives a service's stdout and stderr. It never returns an
// error: os/exec closes the service's pipe when its writer fails, and the
// service would then die of SIGPIPE. Failures are kept and reported by Close.
//
// The file is opened in append mode and its size read on every write, so
// supervisor events appended through other descriptors and external
// truncation are never overwritten or padded with NUL bytes.
type cappedLogWriter struct {
	mu       sync.Mutex
	file     *os.File
	maxBytes int64
	err      error
}

func openCappedLogWriter(path string, maxBytes int64) (*cappedLogWriter, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	writer := &cappedLogWriter{file: file, maxBytes: maxBytes}
	if err := writer.write(nil); err != nil {
		_ = file.Close()
		return nil, err
	}
	return writer, nil
}

func (w *cappedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.write(p); err != nil && w.err == nil {
		w.err = fmt.Errorf("write log: %w", err)
	}
	return len(p), nil
}

func (w *cappedLogWriter) write(p []byte) error {
	if w.maxBytes > 0 {
		info, err := w.file.Stat()
		if err != nil {
			return err
		}
		if !unsharedFile(info) {
			return fmt.Errorf("%s must be a regular unshared file", w.file.Name())
		}
		size := info.Size()
		switch {
		case int64(len(p)) >= w.maxBytes:
			p = p[len(p)-int(w.maxBytes):]
			if err := w.file.Truncate(0); err != nil {
				return err
			}
		case size > w.maxBytes-int64(len(p)):
			// Trim to 75% so a chatty process does not rewrite on every line.
			retain := min(max(0, w.maxBytes-w.maxBytes/4-int64(len(p))), size)
			tail := make([]byte, retain)
			n, err := w.file.ReadAt(tail, size-retain)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if err := w.file.Truncate(0); err != nil {
				return err
			}
			if _, err := w.file.Write(tail[:n]); err != nil {
				return err
			}
		}
	}
	_, err := w.file.Write(p)
	return err
}

// Close closes the log and reports the first write failure, if any.
func (w *cappedLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return errors.Join(w.err, w.file.Close())
}

func appendSupervisorEvent(path, format string, args ...any) error {
	if path == "" {
		return nil
	}
	maxBytes, err := parseMaxLogBytes()
	if err != nil {
		return err
	}
	file, err := openCappedLogWriter(path, maxBytes)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(file, "[stack] at=%s "+format+"\n", append([]any{time.Now().Format(time.RFC3339Nano)}, args...)...)
	return errors.Join(err, file.Close())
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
