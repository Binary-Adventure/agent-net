package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestConcurrentLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "audit.log")
	l := New(path)

	const workers, perWorker = 8, 25
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				l.Log(Event{Event: "receive", From: "a", To: "b", ID: "id", Status: "ok"})
			}
		}()
	}
	wg.Wait()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	count := 0
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("line %d: %v (%s)", count, err, sc.Text())
		}
		if ev.Event != "receive" || ev.From != "a" {
			t.Fatalf("event = %+v", ev)
		}
		if _, err := time.Parse(time.RFC3339Nano, ev.Time); err != nil {
			t.Fatalf("time %q: %v", ev.Time, err)
		}
		count++
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if count != workers*perWorker {
		t.Fatalf("got %d lines, want %d", count, workers*perWorker)
	}
}

func TestNilLoggerSafe(t *testing.T) {
	var l *Logger
	l.Log(Event{Event: "send"})
	if New("") != nil {
		t.Fatalf("New(\"\") should return nil")
	}
}
