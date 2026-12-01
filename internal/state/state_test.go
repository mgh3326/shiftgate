package state_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mgh3326/shiftgate/internal/state"
)

func TestLoadOldStateWithoutLastOpID(t *testing.T) {
	dir := t.TempDir()
	st := state.Store{Dir: dir}
	svcDir := filepath.Join(dir, "web")
	if err := os.MkdirAll(svcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldJSON := `{
  "schema_version": 1,
  "service": "web",
  "generation": 1,
  "rollback_available": false,
  "last_op": "deploy",
  "last_result": "ok"
}
`
	if err := os.WriteFile(st.Path("web"), []byte(oldJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := st.Load("web")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if s.LastOpID != "" {
		t.Fatalf("expected empty LastOpID, got %q", s.LastOpID)
	}
	if s.LastOp != "deploy" || s.LastResult != "ok" {
		t.Fatalf("unexpected state: %+v", s)
	}

	// Saving and reloading round-trips correctly.
	s.LastOpID = "op_123"
	if err := st.Save(s); err != nil {
		t.Fatal(err)
	}
	reloaded, err := st.Load("web")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.LastOpID != "op_123" {
		t.Fatalf("expected op_123, got %q", reloaded.LastOpID)
	}

	// Marshalling with empty LastOpID omits the field.
	s.LastOpID = ""
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["last_op_id"]; ok {
		t.Fatalf("last_op_id should be omitted when empty, got %s", string(b))
	}
}

func TestSaveBinaryRequiresSyncableStateParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a user subject to directory permission checks")
	}
	root := filepath.Join(t.TempDir(), "state")
	st := state.Store{Dir: root}
	lock, err := st.LockService("tool")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if err := os.Chmod(root, 0o100); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0o700)
	pending := &state.BinaryState{Pending: &state.BinaryIntent{Phase: state.BinaryStarting}}
	if err := st.SaveBinary("tool", pending); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("journal write with unsyncable state parent = %v, want permission error", err)
	}
}

func TestSaveBinaryRequiresDurableStateAncestors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a user subject to directory permission checks")
	}
	ancestor := filepath.Join(t.TempDir(), "ancestor")
	st := state.Store{Dir: filepath.Join(ancestor, "nested", "state")}
	lock, err := st.LockService("tool")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()

	if err := os.Chmod(ancestor, 0o100); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(ancestor, 0o700)
	pending := &state.BinaryState{Pending: &state.BinaryIntent{Phase: state.BinaryStarting}}
	if err := st.SaveBinary("tool", pending); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("journal write with unsyncable state ancestor = %v, want permission error", err)
	}
}
