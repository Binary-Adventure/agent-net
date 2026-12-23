package update

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// StatusFileName is the file in data_dir holding the last background check result.
const StatusFileName = "update-check.json"

// Status is the last background version-check result persisted by the daemon.
type Status struct {
	Checked         bool   `json:"checked"`
	Current         string `json:"current"`
	Latest          string `json:"latest,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	CheckedAt       string `json:"checked_at,omitempty"`
	Repo            string `json:"repo,omitempty"`
}

func StatusPath(dataDir string) string {
	return filepath.Join(dataDir, StatusFileName)
}

func ReadStatus(dataDir string) (Status, error) {
	data, err := os.ReadFile(StatusPath(dataDir))
	if err != nil {
		return Status{}, err
	}
	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		return Status{}, err
	}
	return st, nil
}

func writeStatus(path string, st Status) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicWrite(path, data, 0o600)
}
