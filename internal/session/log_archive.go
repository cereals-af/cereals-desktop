package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	logArchiveLimit       = 100 << 20
	logMemoryArchiveLimit = 16 << 20
)

var (
	errArchiveFull       = errors.New("日志归档已达到 100 MiB，采集已停止；请下载后重新开启会话，已接收内容完整保留")
	errMemoryArchiveFull = errors.New("日志内存归档已达到 16 MiB，采集已停止；请下载后重新开启会话，已接收内容完整保留")
)

// logArchive is append-only. Poll and export read the same bytes independently,
// even when the WebView stops acknowledging output while hidden.
type logArchive struct {
	mu      sync.Mutex
	file    *os.File
	path    string
	chunks  logChunks
	size    int64
	limit   int64
	refs    int
	closed  bool
	failure error
}

func defaultArchiveDirs(extra []string) []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(dir string) {
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		if dir == "." {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	if dir := os.TempDir(); dir != "" {
		add(dir)
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		add(filepath.Join(cacheDir, "cereals", "log-archives"))
	}
	for _, dir := range extra {
		add(dir)
	}
	if configDir, err := os.UserConfigDir(); err == nil && configDir != "" {
		add(filepath.Join(configDir, "cereals", "log-archives"))
	}
	return dirs
}

// newLogArchiveIn attempts to create a temporary archive file across candidate
// directories and falls back to a bounded in-memory buffer if none are writable.
func newLogArchiveIn(dirs []string) *logArchive {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			continue
		}
		file, cleanupPath, err := openArchiveFile(dir)
		if err == nil {
			return &logArchive{file: file, path: cleanupPath, limit: logArchiveLimit}
		}
	}
	return &logArchive{limit: logMemoryArchiveLimit}
}

func (a *logArchive) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, errors.New("日志会话已关闭")
	}
	if a.failure != nil {
		return 0, a.failure
	}
	if int64(len(p)) > a.limit-a.size {
		if a.file != nil {
			a.failure = errArchiveFull
		} else {
			a.failure = errMemoryArchiveFull
		}
		return 0, a.failure
	}
	if a.file == nil {
		a.chunks = a.chunks.appendBytes(p)
		a.size += int64(len(p))
		return len(p), nil
	}
	n, err := a.file.WriteAt(p, a.size)
	a.size += int64(n)
	if err != nil {
		a.failure = errors.New("日志临时归档写入失败，采集已停止；已归档内容仍可下载")
	}
	return n, err
}

// readChunk returns at most one renderer update. Completion refers to the
// current archive boundary; only the stream's terminal state makes it final.
func (a *logArchive) readChunk(cursor uint64) ([]byte, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, false, errors.New("日志会话已关闭")
	}
	if cursor > uint64(a.size) {
		return nil, false, errors.New("日志读取位置无效，请重新打开会话")
	}
	remaining := a.size - int64(cursor)
	if remaining == 0 {
		return nil, true, nil
	}
	data := make([]byte, min(remaining, chunkLimit))
	var src io.ReaderAt = a.chunks
	if a.file != nil {
		src = a.file
	}
	if _, err := src.ReadAt(data, int64(cursor)); err != nil {
		return nil, false, errors.New("无法读取日志归档，请检查本地存储")
	}
	return data, remaining == int64(len(data)), nil
}

func (a *logArchive) err() error { a.mu.Lock(); defer a.mu.Unlock(); return a.failure }
func (a *logArchive) close()     { a.mu.Lock(); defer a.mu.Unlock(); a.closed = true; a.cleanup() }
func (a *logArchive) cleanup() {
	if !a.closed || a.refs != 0 {
		return
	}
	if a.file != nil {
		a.file.Close()
		a.file = nil
	}
	if a.path != "" {
		_ = os.Remove(a.path)
		a.path = ""
	}
	a.chunks = nil
}

// Fixed-size blocks bound metadata even for one-byte writes. Bytes already
// published are immutable, so snapshots need only copy the slice headers.
type logChunks [][]byte

func (c logChunks) appendBytes(p []byte) logChunks {
	for len(p) != 0 {
		if len(c) == 0 || len(c[len(c)-1]) == chunkLimit {
			c = append(c, make([]byte, 0, chunkLimit))
		}
		i := len(c) - 1
		n := min(len(p), chunkLimit-len(c[i]))
		c[i] = append(c[i], p[:n]...)
		p = p[n:]
	}
	return c
}

func (c logChunks) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("日志读取位置无效")
	}
	n := 0
	for n < len(p) && off/chunkLimit < int64(len(c)) {
		block := c[off/chunkLimit]
		start := off % chunkLimit
		if start >= int64(len(block)) {
			break
		}
		copied := copy(p[n:], block[start:])
		n += copied
		off += int64(copied)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type LogSnapshot struct {
	Reader   io.Reader
	Bytes    int64
	Filename string
	Context  context.Context
	release  func()
}

func (s *LogSnapshot) Close() {
	if s.release != nil {
		s.release()
	}
}

// OpenLog captures the export boundary before opening a native save dialog.
//
//wails:ignore
func (s *Service) OpenLog(id string) (*LogSnapshot, error) {
	op, err := s.get(id)
	if err != nil {
		return nil, err
	}
	a := op.output.archive
	if a == nil {
		return nil, errors.New("该会话没有日志归档")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.size == 0 {
		return nil, errors.New("当前会话暂无可下载的日志")
	}
	a.refs++
	var reader io.Reader
	if a.file != nil {
		reader = io.NewSectionReader(a.file, 0, a.size)
	} else {
		reader = io.NewSectionReader(slices.Clone(a.chunks), 0, a.size)
	}
	var once sync.Once
	return &LogSnapshot{Reader: reader, Bytes: a.size, Context: op.owner,
		Filename: fmt.Sprintf("%s_%s_%s_%s.log", op.request.Target.Namespace, op.request.Target.Name, op.request.Container, time.Now().Format("20060102-150405")),
		release:  func() { once.Do(func() { a.mu.Lock(); defer a.mu.Unlock(); a.refs--; a.cleanup() }) }}, nil
}

// FileTarget identifies the immutable owner of an independent file transfer.
type FileTarget struct {
	Request      Request
	ConnectionID string
	Context      context.Context
}

//wails:ignore
func (s *Service) FileTarget(id string) (FileTarget, error) {
	op, err := s.get(id)
	if err != nil {
		return FileTarget{}, err
	}
	if op.request.Kind != "exec" || op.owner.Err() != nil {
		return FileTarget{}, errors.New("请从有效的终端会话传输文件")
	}
	return FileTarget{Request: op.request, ConnectionID: op.connectionID, Context: op.owner}, nil
}

// Touch retains completed logs while their view is still mounted.
func (s *Service) Touch(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.sessions[id]
	if op == nil {
		return errors.New("会话不存在或已过期")
	}
	op.touched = time.Now()
	return nil
}
