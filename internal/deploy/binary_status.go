package deploy

import (
	"encoding/json"
	"errors"

	"github.com/mgh3326/shiftgate/internal/state"
)

type BinaryStatus struct {
	Name         string               `json:"name"`
	Kind         string               `json:"kind"`
	InstalledTag string               `json:"installed_tag"`
	SHA256       string               `json:"sha256"`
	Previous     *state.BinaryRelease `json:"previous"`
	Hold         *state.BinaryHold    `json:"hold"`
	ManualHold   *state.ManualHold    `json:"manual_hold"`
	Gate         *state.BinaryGate    `json:"gate"`
	LastOp       *state.BinaryOp      `json:"last_op"`
	Pending      *BinaryPendingStatus `json:"pending,omitempty"`
	Locked       bool                 `json:"locked,omitempty"`
	Errors       []string             `json:"errors,omitempty"`
}

type BinaryPendingStatus struct {
	OpID         string            `json:"op_id"`
	Op           string            `json:"op"`
	Tag          string            `json:"tag"`
	Phase        state.BinaryPhase `json:"phase"`
	RollbackStep string            `json:"rollback_step,omitempty"`
}

func (g *Gate) BinaryStatus(name string) BinaryStatus {
	result := BinaryStatus{Name: name, Kind: "binary"}
	locked, err := g.Store.ServiceLocked(name)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
	}
	result.Locked = locked
	cur, err := g.Store.LoadBinary(name)
	if err != nil {
		if !errors.Is(err, state.ErrNoState) {
			result.Errors = append(result.Errors, err.Error())
		}
		return result
	}
	result.InstalledTag, result.SHA256 = cur.InstalledTag, cur.InstalledSHA256
	result.Hold, result.ManualHold, result.Gate, result.LastOp = cur.Hold, cur.ManualHold, cur.Gate, cur.LastOp
	result.Previous = cur.Previous()
	if p := cur.Pending; p != nil {
		result.Pending = &BinaryPendingStatus{OpID: p.OpID, Op: p.Op, Tag: p.Tag, Phase: p.Phase, RollbackStep: p.RollbackStep}
	}
	return result
}

func (s ServiceStatus) MarshalJSON() ([]byte, error) {
	if s.Binary != nil {
		return json.Marshal(s.Binary)
	}
	type containerStatus ServiceStatus
	return json.Marshal(containerStatus(s))
}
