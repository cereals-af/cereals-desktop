package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestBackgroundLogsArchiveAndReplayWithoutPolling(t *testing.T) {
	for _, storage := range []string{"file", "memory"} {
		t.Run(storage, func(t *testing.T) {
			payload := bytes.Repeat([]byte("日志 sample\n"), 81920)
			start := make(chan struct{})
			written := make(chan error, 1)
			s, _ := setup(t, func(ctx context.Context, _ Request, streams Streams) (Outcome, error) {
				select {
				case <-start:
				case <-ctx.Done():
					return Outcome{}, ctx.Err()
				}
				streams.Ready(0)
				_, err := io.Copy(streams.Output, io.LimitReader(bytes.NewReader(payload), int64(len(payload))))
				written <- err
				return Outcome{}, err
			})
			s.archiveDirs = []string{filepath.Join(t.TempDir(), "日志 归档")}
			if storage == "memory" {
				s.archiveDirs = []string{}
			}
			req := request()
			req.Kind, req.Follow, req.TailLines = "logs", true, 500
			id, err := s.Start(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close(id)
			op, err := s.get(id)
			if err != nil {
				t.Fatal(err)
			}
			if (op.output.archive.file != nil) != (storage == "file") {
				t.Fatalf("expected %s archive", storage)
			}
			s.SetBackground(true)
			close(start)
			select {
			case err := <-written:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("log collection blocked by suspended renderer")
			}
			snapshot, err := s.OpenLog(id)
			if err != nil {
				t.Fatal(err)
			}
			defer snapshot.Close()
			got, err := io.ReadAll(snapshot.Reader)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("background archive: %d bytes, error %v", len(got), err)
			}
			s.SetBackground(false)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			first, err := s.Poll(ctx, id, 0)
			if err != nil || first.Done || first.Cursor == 0 || first.Cursor > chunkLimit {
				t.Fatalf("first chunk: cursor=%d done=%v err=%v", first.Cursor, first.Done, err)
			}
			if _, err := s.Poll(ctx, id, first.Cursor+1); err == nil {
				t.Fatal("accepted a cursor beyond the last delivered byte")
			}
			var replay bytes.Buffer
			var update Update
			for !update.Done {
				update, err = s.Poll(ctx, id, update.Cursor)
				if err != nil {
					t.Fatal(err)
				}
				chunk, err := base64.StdEncoding.DecodeString(update.Data)
				if err != nil || len(chunk) > chunkLimit {
					t.Fatalf("invalid chunk: %d bytes, error %v", len(chunk), err)
				}
				replay.Write(chunk)
				if update.Cursor != uint64(replay.Len()) {
					t.Fatalf("cursor %d, received %d", update.Cursor, replay.Len())
				}
			}
			if update.State != "completed" || !bytes.Equal(replay.Bytes(), payload) {
				t.Fatalf("foreground replay: %s, %d bytes", update.State, replay.Len())
			}
			if _, err := s.Poll(ctx, id, 0); err == nil {
				t.Fatal("accepted a stale cursor")
			}
		})
	}
}

func TestHiddenWindowRetainsSessionButResumeRestoresExpiry(t *testing.T) {
	service, _ := setup(t, func(ctx context.Context, _ Request, _ Streams) (Outcome, error) {
		<-ctx.Done()
		return Outcome{}, ctx.Err()
	})
	id, err := service.Start(t.Context(), request())
	if err != nil {
		t.Fatal(err)
	}
	service.SetBackground(true)
	service.expire(time.Now().Add(time.Hour))
	if _, err := service.get(id); err != nil {
		t.Fatal("hidden window lost its session", err)
	}
	service.SetBackground(false)
	service.expire(time.Now().Add(30 * time.Second))
	if _, err := service.get(id); err != nil {
		t.Fatal("resume did not grant a fresh lease", err)
	}
	service.expire(time.Now().Add(time.Minute))
	if _, err := service.get(id); err == nil {
		t.Fatal("abandoned foreground session was not reclaimed")
	}
}

func TestHiddenSessionStillStopsOnDisconnect(t *testing.T) {
	stopped := make(chan struct{})
	service, disconnect := setup(t, func(ctx context.Context, _ Request, _ Streams) (Outcome, error) {
		<-ctx.Done()
		close(stopped)
		return Outcome{}, ctx.Err()
	})
	if _, err := service.Start(t.Context(), request()); err != nil {
		t.Fatal(err)
	}
	service.SetBackground(true)
	disconnect()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("background mode kept a disconnected session alive")
	}
}

func TestHideDoesNotRescueAlreadyAbandonedSession(t *testing.T) {
	service, _ := setup(t, func(ctx context.Context, _ Request, _ Streams) (Outcome, error) {
		<-ctx.Done()
		return Outcome{}, ctx.Err()
	})
	id, err := service.Start(t.Context(), request())
	if err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	service.sessions[id].touched = time.Now().Add(-time.Minute)
	service.mu.Unlock()
	service.SetBackground(true)
	if _, err := service.get(id); err == nil {
		t.Fatal("hide retained an already abandoned session")
	}
}
