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

func prepareLogs(configs []serviceConfig) error {
	for _, cfg := range configs {
		previous := cfg.LogFile + ".previous"
		if info, err := os.Stat(cfg.LogFile); err == nil && info.Size() > 0 {
			if info.IsDir() {
				return fmt.Errorf("prepare %s log: %s is a directory", cfg.Key, cfg.LogFile)
			}
			if err := os.Remove(previous); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove previous %s log: %w", cfg.Key, err)
			}
			if err := os.Rename(cfg.LogFile, previous); err != nil {
				return fmt.Errorf("rotate %s log: %w", cfg.Key, err)
			}
			if err := os.Chmod(previous, 0o600); err != nil {
				return fmt.Errorf("secure previous %s log: %w", cfg.Key, err)
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect %s log: %w", cfg.Key, err)
		}
		if err := os.WriteFile(cfg.LogFile, nil, 0o600); err != nil {
			return fmt.Errorf("create %s log: %w", cfg.Key, err)
		}
		if err := os.Chmod(cfg.LogFile, 0o600); err != nil {
			return fmt.Errorf("secure %s log: %w", cfg.Key, err)
		}
	}
	return nil
}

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
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "failed to read log: " + err.Error()
	}

	const chunkSize int64 = 32 * 1024
	position := info.Size()
	chunks := make([][]byte, 0, 4)
	newlines := 0
	for position > 0 && newlines <= maxLines {
		size := min(chunkSize, position)
		position -= size
		chunk := make([]byte, size)
		if _, err := file.ReadAt(chunk, position); err != nil {
			return "failed to read log: " + err.Error()
		}
		newlines += bytes.Count(chunk, []byte{'\n'})
		chunks = append(chunks, chunk)
	}

	var raw []byte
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
	if err := capLogFile(path, maxBytes); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &cappedLogWriter{file: file, maxBytes: maxBytes}, nil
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
		size := info.Size()
		switch {
		case int64(len(p)) >= w.maxBytes:
			p = p[len(p)-int(w.maxBytes):]
			if err := w.file.Truncate(0); err != nil {
				return err
			}
		case size+int64(len(p)) > w.maxBytes:
			// Trim to 75% so a chatty process does not rewrite on every line.
			retain := min(max(0, w.maxBytes*3/4-int64(len(p))), size)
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

func capLogFile(path string, maxBytes int64) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Size() <= maxBytes {
		return nil
	}

	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	// Trim to 75% so a chatty process does not force a full rewrite on every
	// heartbeat as soon as it appends one byte beyond the configured cap.
	retainedBytes := maxBytes * 3 / 4
	start := info.Size() - retainedBytes
	if start < 0 {
		start = 0
	}

	if _, err := file.Seek(start, 0); err != nil {
		return err
	}

	buf := bytes.NewBuffer(make([]byte, 0, maxBytes))
	if _, err := buf.ReadFrom(file); err != nil {
		return err
	}

	return os.WriteFile(path, buf.Bytes(), 0o600)
}
