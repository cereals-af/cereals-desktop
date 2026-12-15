package session

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogArchiveSnapshotBoundaryAndClose(t *testing.T) {
	more := make(chan struct{})
	service, _ := setup(t, func(ctx context.Context, _ Request, streams Streams) (Outcome, error) {
		streams.Ready(0)
		if _, err := io.WriteString(streams.Output, "first\n"); err != nil {
			return Outcome{}, err
		}
		select {
		case <-more:
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		}
		_, err := io.WriteString(streams.Output, "later\n")
		return Outcome{}, err
	})
	r := request()
	r.Kind = "logs"
	r.TailLines = 500
	r.Follow = true
	id, err := service.Start(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	update, err := service.Poll(t.Context(), id, 0)
	if err != nil || update.Cursor != 6 {
		t.Fatalf("%+v %v", update, err)
	}
	snapshot, err := service.OpenLog(id)
	if err != nil {
		t.Fatal(err)
	}
	close(more)
	for !update.Done {
		update, err = service.Poll(t.Context(), id, update.Cursor)
		if err != nil {
			t.Fatal(err)
		}
	}
	full, err := service.OpenLog(id)
	if err != nil {
		t.Fatal(err)
	}
	op, _ := service.get(id)
	service.Close(id)
	if op.owner.Err() == nil {
		t.Fatal("closing did not cancel transfer/export owner")
	}
	data, err := io.ReadAll(snapshot.Reader)
	if err != nil || string(data) != "first\n" {
		t.Fatalf("snapshot boundary changed %q %v", data, err)
	}
	data, err = io.ReadAll(full.Reader)
	if err != nil || string(data) != "first\nlater\n" {
		t.Fatalf("completed archive missing bytes %q %v", data, err)
	}
	snapshot.Close()
	full.Close()
	full.Close()
	if op.output.archive.file != nil {
		t.Fatal("snapshot references leaked archive")
	}
}

func TestLogArchiveLimitRetainsAcceptedBytes(t *testing.T) {
	a := newLogArchiveIn([]string{t.TempDir()})
	defer a.close()
	if a.file == nil {
		t.Fatal("expected file archive")
	}
	a.limit = 5
	if _, err := a.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if n, err := a.Write([]byte("later")); n != 0 || err != errArchiveFull {
		t.Fatalf("limit n=%d err=%v", n, err)
	}
	data := make([]byte, 5)
	if _, err := a.file.ReadAt(data, 0); err != nil || string(data) != "hello" {
		t.Fatalf("archive changed %q %v", data, err)
	}
}

func TestCompletedLogsRetainLeaseUntilViewCloses(t *testing.T) {
	service, _ := setup(t, func(_ context.Context, _ Request, streams Streams) (Outcome, error) {
		_, err := io.WriteString(streams.Output, "finished")
		return Outcome{}, err
	})
	r := request()
	r.Kind = "logs"
	r.TailLines = 100
	id, err := service.Start(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	var update Update
	for !update.Done {
		update, err = service.Poll(t.Context(), id, update.Cursor)
		if err != nil {
			t.Fatal(err)
		}
	}
	service.mu.Lock()
	service.sessions[id].touched = time.Now().Add(-time.Minute)
	service.mu.Unlock()
	if err = service.Touch(id); err != nil {
		t.Fatal(err)
	}
	service.SetBackground(true)
	service.expire(time.Now().Add(time.Hour))
	snapshot, err := service.OpenLog(id)
	if err != nil {
		t.Fatal("hidden completed logs were reclaimed", err)
	}
	snapshot.Close()
	service.SetBackground(false)
	service.expire(time.Now().Add(time.Minute))
	if _, err = service.OpenLog(id); err == nil {
		t.Fatal("abandoned archive was not reclaimed")
	}
}

func TestArchiveFailureEndsStreamWithActionableMessage(t *testing.T) {
	gate := make(chan struct{})
	service, _ := setup(t, func(ctx context.Context, _ Request, streams Streams) (Outcome, error) {
		// Let the test lower the bound before the producer writes.
		select {
		case <-gate:
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		}
		streams.Ready(0)
		_, err := io.Copy(streams.Output, strings.NewReader(strings.Repeat("x", 100)))
		return Outcome{}, err
	})
	r := request()
	r.Kind = "logs"
	r.TailLines = 100
	id, err := service.Start(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	op, _ := service.get(id)
	op.output.archive.limit = 10
	close(gate)
	var update Update
	for !update.Done {
		update, err = service.Poll(t.Context(), id, update.Cursor)
		if err != nil {
			t.Fatal(err)
		}
	}
	if update.State != "stopped" || !strings.Contains(update.Message, "归档已达到") {
		t.Fatalf("%+v", update)
	}
}

func TestLogArchiveFallsBackToWritableDirectory(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	fallback := filepath.Join(t.TempDir(), "fallback")
	a := newLogArchiveIn([]string{blocked, fallback})
	defer a.close()
	if a.file == nil {
		t.Fatal("expected fallback directory to back archive with a temp file")
	}
	if _, err := a.Write([]byte("ok\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	if _, err := a.file.ReadAt(buf, 0); err != nil || string(buf) != "ok\n" {
		t.Fatalf("fallback file read=%q err=%v", buf, err)
	}
	a.close()
	if files, err := os.ReadDir(fallback); err != nil || len(files) != 0 {
		t.Fatalf("temporary archive not cleaned up: files=%d err=%v", len(files), err)
	}
}

func TestSmallMemoryWritesReplayAcrossBlockBoundaries(t *testing.T) {
	a := newLogArchiveIn(nil)
	defer a.close()
	data := bytes.Repeat([]byte("abc"), chunkLimit)
	for i := range data {
		if _, err := a.Write(data[i : i+1]); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.chunks) != 3 {
		t.Fatalf("one-byte writes produced %d blocks, want 3", len(a.chunks))
	}
	const offset = chunkLimit - 7
	got, end, err := a.readChunk(offset)
	if err != nil || end || !bytes.Equal(got, data[offset:offset+chunkLimit]) {
		t.Fatalf("cross-block read: bytes=%d end=%v err=%v", len(got), end, err)
	}
}

func TestLogArchiveFallsBackToMemoryWhenNoTempDirIsWritable(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	more := make(chan struct{})
	service, _ := setup(t, func(ctx context.Context, _ Request, streams Streams) (Outcome, error) {
		streams.Ready(0)
		if _, err := io.WriteString(streams.Output, "first\n"); err != nil {
			return Outcome{}, err
		}
		select {
		case <-more:
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		}
		_, err := io.WriteString(streams.Output, "later\n")
		return Outcome{}, err
	})
	service.archiveDirs = []string{blocked}
	r := request()
	r.Kind = "logs"
	r.TailLines = 200
	r.Follow = true
	id, err := service.Start(t.Context(), r)
	if err != nil {
		t.Fatalf("expected memory fallback when temp dirs fail: %v", err)
	}
	update, err := service.Poll(t.Context(), id, 0)
	if err != nil || update.Cursor != 6 {
		t.Fatalf("%+v %v", update, err)
	}
	firstSnap, err := service.OpenLog(id)
	if err != nil {
		t.Fatal(err)
	}
	close(more)
	for !update.Done {
		update, err = service.Poll(t.Context(), id, update.Cursor)
		if err != nil {
			t.Fatal(err)
		}
	}
	fullSnap, err := service.OpenLog(id)
	if err != nil {
		t.Fatal(err)
	}
	op, _ := service.get(id)
	if op.output.archive.file != nil {
		t.Fatal("expected in-memory archive fallback")
	}
	service.Close(id)
	data, err := io.ReadAll(firstSnap.Reader)
	if err != nil || string(data) != "first\n" {
		t.Fatalf("memory snapshot boundary=%q err=%v", data, err)
	}
	data, err = io.ReadAll(fullSnap.Reader)
	if err != nil || string(data) != "first\nlater\n" {
		t.Fatalf("memory full snapshot=%q err=%v", data, err)
	}
	firstSnap.Close()
	fullSnap.Close()
	if op.output.archive.chunks != nil {
		t.Fatal("memory archive chunks leaked after snapshot release")
	}
}

func TestMemoryArchiveLimitRetainsAcceptedBytes(t *testing.T) {
	a := newLogArchiveIn([]string{})
	defer a.close()
	a.limit = 5
	if _, err := a.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if n, err := a.Write([]byte("later")); n != 0 || err != errMemoryArchiveFull {
		t.Fatalf("limit n=%d err=%v", n, err)
	}
	reader := io.NewSectionReader(a.chunks, 0, a.size)
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != "hello" {
		t.Fatalf("memory archive data=%q err=%v", data, err)
	}
}

func TestLogArchiveDeferredCleanupRemovesFileAfterSnapshotsRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deferred.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	a := &logArchive{file: file, path: path, limit: logArchiveLimit}
	if _, err := a.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	a.refs = 1
	a.close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file removed while snapshot ref still active: %v", err)
	}
	a.mu.Lock()
	a.refs--
	a.cleanup()
	a.mu.Unlock()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("deferred cleanup file still exists: %v", err)
	}
}
