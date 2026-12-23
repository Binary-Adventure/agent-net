package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Binary-Adventure/agent-net/internal/identity"
)

func writeDoctorConfig(t *testing.T, dir string) (string, string) {
	t.Helper()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dir, "config.json")
	dataDirJSON, err := json.Marshal(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"name":"doc","listen":"127.0.0.1:0","local_api":"127.0.0.1:0","data_dir":` + string(dataDirJSON) + `,"peers":[]}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dataDir
}

func TestDoctorReportsConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath, dataDir := writeDoctorConfig(t, dir)
	if _, err := identity.Init(dataDir); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	rc := runDoctor([]string{"-c", cfgPath}, &buf)
	out := buf.String()
	if rc != 0 {
		t.Fatalf("runDoctor exit = %d, output:\n%s", rc, out)
	}
	if !strings.Contains(out, "OK config:") {
		t.Fatalf("output missing OK config:\n%s", out)
	}
	if !strings.Contains(out, "WARN local_api:") || !strings.Contains(out, "WARN listen:") {
		t.Fatalf("output missing warnings:\n%s", out)
	}
	if strings.Contains(out, "FAIL ") {
		t.Fatalf("unexpected FAIL in output:\n%s", out)
	}
}

func TestDoctorFailsOnMissingIdentity(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeDoctorConfig(t, dir)
	var buf bytes.Buffer
	rc := runDoctor([]string{"-c", cfgPath}, &buf)
	out := buf.String()
	if rc != 1 {
		t.Fatalf("runDoctor exit = %d, want 1; output:\n%s", rc, out)
	}
	if !strings.Contains(out, "FAIL identity:") {
		t.Fatalf("output missing FAIL identity:\n%s", out)
	}
}
