package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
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

// BinarySavedRecord retains an older forward failure during unit rollback.
type BinarySavedRecord struct {
	Payload json.RawMessage `json:"payload"`
	Handled bool            `json:"handled,omitempty"`
}

type BinaryIntent struct {
	OpID           string       `json:"op_id"`
	Op             string       `json:"op"`
	Tag            string       `json:"tag"`
	Phase          BinaryPhase  `json:"phase"`
	InstallPath    string       `json:"install_path"`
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
	RollbackFailedStep       string             `json:"rollback_failed_step,omitempty"`
	ForwardRecord            *BinarySavedRecord `json:"forward_record,omitempty"`
	RollbackRecordsJournaled bool               `json:"rollback_records_journaled,omitempty"`
}

type BinaryPendingRecord struct {
	OpID    string          `json:"op_id"`
	Step    string          `json:"step"`
	SHA256  string          `json:"sha256"`
	Payload json.RawMessage `json:"payload"`
}

type BinaryOp struct {
	OpID   string `json:"op_id"`
	Op     string `json:"op"`
	Tag    string `json:"tag"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
}

type BinaryState struct {
	Kind            string                `json:"kind"`
	InstalledTag    string                `json:"installed_tag"`
	InstalledAsset  *string               `json:"installed_asset"`
	InstalledSHA256 string                `json:"installed_sha256"`
	InstalledCommit *string               `json:"installed_commit"`
	Kept            []BinaryRelease       `json:"kept"`
	Hold            *BinaryHold           `json:"hold"`
	ManualHold      *ManualHold           `json:"manual_hold"`
	Gate            *BinaryGate           `json:"gate"`
	Pending         *BinaryIntent         `json:"pending"`
	LastOp          *BinaryOp             `json:"last_op,omitempty"`
	PendingRecords  []BinaryPendingRecord `json:"pending_records,omitempty"`
}

func (s *BinaryState) Installed(path string) *BinaryRelease {
	if s.InstalledTag == "" {
		return nil
	}
	return &BinaryRelease{Tag: s.InstalledTag, Asset: s.InstalledAsset, SHA256: s.InstalledSHA256, Commit: s.InstalledCommit, Path: path}
}

func (s *BinaryState) Previous() *BinaryRelease {
	for _, kept := range s.Kept {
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

// LockBinaryRecordDrain serializes deliveries for one binary. Service
// transitions never take this lock.
func (st Store) LockBinaryRecordDrain(name string) (*Lock, error) {
	return flock(filepath.Join(st.serviceDir(name), "records.lock"), syscall.LOCK_EX)
}

func (st Store) lockBinaryStateWrite(name string) (*Lock, error) {
	if err := os.Mkdir(st.serviceDir(name), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return lockWait(filepath.Join(st.serviceDir(name), "state-write.lock"), syscall.LOCK_EX, 30*time.Second)
}

func (st Store) SaveBinary(name string, s *BinaryState) error {
	lock, err := st.lockBinaryStateWrite(name)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	return st.writeBinary(name, s)
}

// SaveBinaryTransition writes service state with the latest record list.
// The caller owns the service lock. A concurrent record acknowledgement
// may only change PendingRecords, which are merged under the write lock.
func (st Store) SaveBinaryTransition(name string, s *BinaryState, added []BinaryPendingRecord) error {
	lock, err := st.lockBinaryStateWrite(name)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	latest, err := st.LoadBinary(name)
	switch {
	case err == nil:
		s.PendingRecords = latest.PendingRecords
	case errors.Is(err, ErrNoState):
		s.PendingRecords = nil
	default:
		return err
	}
	for _, entry := range added {
		if !slices.ContainsFunc(s.PendingRecords, entry.sameKey) {
			s.PendingRecords = append(s.PendingRecords, entry)
		}
	}
	return st.writeBinary(name, s)
}

func (st Store) AcknowledgeBinaryRecords(name string, delivered []BinaryPendingRecord) error {
	lock, err := st.lockBinaryStateWrite(name)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	latest, err := st.LoadBinary(name)
	if err != nil {
		return err
	}
	latest.PendingRecords = slices.DeleteFunc(latest.PendingRecords, func(entry BinaryPendingRecord) bool {
		return slices.ContainsFunc(delivered, entry.sameKey)
	})
	return st.writeBinary(name, latest)
}

func (entry BinaryPendingRecord) sameKey(other BinaryPendingRecord) bool {
	return entry.OpID == other.OpID && entry.Step == other.Step && entry.SHA256 == other.SHA256
}

func (st Store) writeBinary(name string, s *BinaryState) error {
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
