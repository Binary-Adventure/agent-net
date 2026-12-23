package update

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckLatest(t *testing.T) {
	srv := startFakeRelease(t, "v9.9.9", "", nil, false)

	res, err := Check(context.Background(), Options{
		CurrentVersion: "v0.7.1",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.UpdateAvailable || res.Current != "v0.7.1" || res.Latest != "v9.9.9" || res.Message != "update available" {
		t.Fatalf("result = %+v", res)
	}

	res, err = Check(context.Background(), Options{
		CurrentVersion: "v9.9.9",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res.UpdateAvailable || res.Message != "already up to date" {
		t.Fatalf("up-to-date result = %+v", res)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCheckerLogsAvailableUpdateAndStops(t *testing.T) {
	srv := startFakeRelease(t, "v9.9.9", "", nil, false)
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := &Checker{
		Logger:         logger,
		CurrentVersion: "v0.7.1",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Interval:       time.Hour,
		InitialDelay:   0,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		out := buf.String()
		if strings.Contains(out, "agentnet update available") && strings.Contains(out, "latest=v9.9.9") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log not written in time: %q", out)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestCheckerWritesStatusFile(t *testing.T) {
	srv := startFakeRelease(t, "v9.9.9", "", nil, false)
	dir := t.TempDir()
	c := &Checker{
		CurrentVersion: "v0.7.1",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Interval:       time.Hour,
		StatusPath:     StatusPath(dir),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var st Status
	var lastErr error
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, lastErr = ReadStatus(dir)
		if lastErr == nil && st.Checked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status not written in time: %v", lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Current != "v0.7.1" || st.Latest != "v9.9.9" || !st.UpdateAvailable || st.CheckedAt == "" || st.Repo != DefaultRepo {
		t.Fatalf("status = %+v", st)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	if _, err := ReadStatus(t.TempDir()); err == nil {
		t.Fatal("ReadStatus on missing file returned nil error")
	}
}
