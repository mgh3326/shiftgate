package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
)

type ManualHold struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

type BinaryHold struct {
	Tag    string    `json:"tag"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

type BinaryGate struct {
	Tag       string    `json:"tag"`
	Verdict   string    `json:"verdict"`
	Reason    string    `json:"reason"`
	CheckedAt time.Time `json:"checked_at"`
}

// BinaryRelease identifies installed bytes, a download, or a kept copy.
// Adopted installations have a tag and checksum but no asset or commit.
type BinaryRelease struct {
	Tag    string  `json:"tag"`
	Asset  *string `json:"asset"`
	SHA256 string  `json:"sha256"`
	Commit *string `json:"commit"`
	Path   string  `json:"path"`
}

type BinaryPhase string

const (
	BinaryStaging            BinaryPhase = "staging"
	BinaryStarting           BinaryPhase = "starting"
	BinaryFinalizing         BinaryPhase = "finalizing"
	BinaryRollbackFinalizing BinaryPhase = "rollback_finalizing"
	BinaryRollingBack        BinaryPhase = "rolling_back"
)

type BinaryIntent struct {
	OpID          string          `json:"op_id"`
	Op            string          `json:"op"`
	Tag           string          `json:"tag"`
	Phase         BinaryPhase     `json:"phase"`
	InstallPath   string          `json:"install_path"`
	CreatedTarget bool            `json:"created_target"`
	RollbackStep  string          `json:"rollback_step"`
	Record        json.RawMessage `json:"record"`
	RecordHandled bool            `json:"record_handled,omitempty"`
	Candidate     BinaryRelease   `json:"candidate"`
	Previous      *BinaryRelease  `json:"previous,omitempty"`
}

type BinaryOp struct {
	OpID   string `json:"op_id"`
	Op     string `json:"op"`
	Tag    string `json:"tag"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
}

type BinaryState struct {
	Kind            string          `json:"kind"`
	InstalledTag    string          `json:"installed_tag"`
	InstalledAsset  *string         `json:"installed_asset"`
	InstalledSHA256 string          `json:"installed_sha256"`
	InstalledCommit *string         `json:"installed_commit"`
	Kept            []BinaryRelease `json:"kept"`
	Hold            *BinaryHold     `json:"hold"`
	ManualHold      *ManualHold     `json:"manual_hold"`
	Gate            *BinaryGate     `json:"gate"`
	Pending         *BinaryIntent   `json:"pending"`
	LastOp          *BinaryOp       `json:"last_op,omitempty"`
}

func (s *BinaryState) Installed(path string) *BinaryRelease {
	if s.InstalledTag == "" {
		return nil
	}
	return &BinaryRelease{Tag: s.InstalledTag, Asset: s.InstalledAsset, SHA256: s.InstalledSHA256, Commit: s.InstalledCommit, Path: path}
}

func (s *BinaryState) Previous() *BinaryRelease {
	for _, kept := range s.Kept {
		if kept.Tag != s.InstalledTag {
			return &kept
		}
	}
	return nil
}

func (s *BinaryState) Install(r BinaryRelease) {
	s.InstalledTag, s.InstalledAsset, s.InstalledSHA256, s.InstalledCommit = r.Tag, r.Asset, r.SHA256, r.Commit
}

func (st Store) LoadBinary(name string) (*BinaryState, error) {
	path := st.Path(name)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoState
	}
	if err != nil {
		return nil, err
	}
	var s BinaryState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("state %s is corrupt: %w", path, err)
	}
	if s.Kind != "binary" {
		return nil, fmt.Errorf("state %s: kind %q is not a binary", path, s.Kind)
	}
	if s.Pending != nil && string(s.Pending.Record) == "null" {
		s.Pending.Record = nil
	}
	if s.InstalledTag != "" && !config.ValidReleaseTag(s.InstalledTag) {
		return nil, fmt.Errorf("state %s: invalid installed tag %q", path, s.InstalledTag)
	}
	return &s, nil
}

func (st Store) SaveBinary(name string, s *BinaryState) error {
	s.Kind = "binary"
	if s.Kept == nil {
		s.Kept = []BinaryRelease{}
	}
	// Marshal without indentation so a pending record retains its compact
	// wire representation when the intent is read for replay.
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	dir := st.serviceDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	// A directory visible to our process may have just been created by a
	// concurrent operation. Sync all ancestors before publishing the intent.
	for parent := filepath.Dir(resolved); ; parent = filepath.Dir(parent) {
		if err := syncDir(parent); err != nil {
			return fmt.Errorf("sync binary state ancestor %s: %w", parent, err)
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	return WriteFileAtomic(st.Path(name), append(b, '\n'), 0o600)
}
