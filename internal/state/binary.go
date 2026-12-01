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
	Tag    string       `json:"tag"`
	Asset  *string      `json:"asset"`
	SHA256 string       `json:"sha256"`
	Commit *string      `json:"commit"`
	Path   string       `json:"path"`
	Inode  *BinaryInode `json:"inode,omitempty"`
}

type BinaryInode struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

type BinaryWork struct {
	Path  string      `json:"path"`
	Inode BinaryInode `json:"inode"`
}

type BinaryPhase string

const (
	BinaryStaging            BinaryPhase = "staging"
	BinaryStarting           BinaryPhase = "starting"
	BinaryVerifying          BinaryPhase = "verifying"
	BinaryFinalizing         BinaryPhase = "finalizing"
	BinaryRollbackFinalizing BinaryPhase = "rollback_finalizing"
	BinaryRollingBack        BinaryPhase = "rolling_back"
)

// BinaryStop journals the forward stop of a unit that has stop and start
// commands. "stopping" is saved before the stop command runs; "stopped" once
// it returned 0 and the unit was inactive. Both mean the service may be down.
type BinaryStop string

const (
	BinaryStopping BinaryStop = "stopping"
	BinaryStopped  BinaryStop = "stopped"
)

type BinaryIntent struct {
	OpID           string       `json:"op_id"`
	Op             string       `json:"op"`
	Tag            string       `json:"tag"`
	Phase          BinaryPhase  `json:"phase"`
	InstallPath    string       `json:"install_path"`
	Target         string       `json:"target,omitempty"`
	LinkWork       *BinaryWork  `json:"link_work,omitempty"`
	LinkWorkTarget string       `json:"link_work_target,omitempty"`
	CreatedTarget  bool         `json:"created_target"`
	Staged         *BinaryWork  `json:"staged,omitempty"`
	StagedComplete bool         `json:"staged_complete"`
	BackupWork     *BinaryWork  `json:"backup_work,omitempty"`
	RestoreFrom    *BinaryInode `json:"restore_from,omitempty"`
	// SwitchComplete also covers an install that already matched the candidate.
	SwitchComplete bool            `json:"switch_complete,omitempty"`
	RestartDone    bool            `json:"restart_done,omitempty"`
	FailedStep     string          `json:"failed_step,omitempty"`
	GateExitCode   int             `json:"gate_exit_code,omitempty"`
	RollbackStep   string          `json:"rollback_step"`
	RollbackPID    int             `json:"rollback_pid,omitempty"`
	Record         json.RawMessage `json:"record"`
	RecordHandled  bool            `json:"record_handled,omitempty"`
	Candidate      BinaryRelease   `json:"candidate"`
	Previous       *BinaryRelease  `json:"previous,omitempty"`

	// The failed step can differ from the next step that recover runs.
	RollbackFailedStep string `json:"rollback_failed_step,omitempty"`

	// Stop and BeforeStartDone belong to units with stop and start commands.
	// BeforeStartDone counts the before_start hooks of the current direction
	// (forward, then rollback) that returned 0; a replay resumes after them.
	Stop            BinaryStop `json:"stop,omitempty"`
	BeforeStartDone int        `json:"before_start_done,omitempty"`
	// NoHold marks an attempt whose failure is not the release's (the install
	// directory changed, or a foreign file was in the way): it sets no hold.
	NoHold bool `json:"no_hold,omitempty"`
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
	InstalledTarget string          `json:"installed_target,omitempty"`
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
		if s.InstalledTarget != "" {
			if filepath.Base(kept.Path) != s.InstalledTarget {
				return &kept
			}
			continue
		}
		if kept.Tag != s.InstalledTag || kept.SHA256 != s.InstalledSHA256 {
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
	if err := os.Mkdir(st.serviceDir(name), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// The operator provisions state_dir. Anchor the service directory
	// entry before publishing a state file that can authorize a switch.
	if err := syncDir(st.Dir); err != nil {
		return fmt.Errorf("sync binary state directory: %w", err)
	}
	return WriteFileAtomic(st.Path(name), append(b, '\n'), 0o600)
}
