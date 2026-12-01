package deploy

import (
	"context"
	"strings"

	"github.com/mgh3326/shiftgate/internal/state"
)

func (g *Gate) Hold(ctx context.Context, name, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fail(CodeUsage, "hold needs --reason TEXT")
	}
	return g.setManualHold(ctx, name, &state.ManualHold{Reason: reason, At: g.now()})
}

func (g *Gate) Unhold(ctx context.Context, name string) error {
	return g.setManualHold(ctx, name, nil)
}

func (g *Gate) setManualHold(ctx context.Context, name string, hold *state.ManualHold) error {
	if g.Cfg.Binary(name) != nil {
		_, err := g.runLockedBinary(ctx, name, func(r *binaryRun) (*BinaryResult, error) {
			if r.bin.Unit == nil {
				pendingOp := ""
				if r.cur.Pending != nil {
					pendingOp = r.cur.Pending.OpID
				}
				r.retryRecords(ctx, name, pendingOp, r)
			}
			if r.cur.ManualHold == nil && hold == nil {
				return nil, nil
			}
			r.cur.ManualHold = hold
			return nil, r.save()
		})
		return err
	}
	ss, err := g.begin(ctx, name)
	if err != nil {
		return err
	}
	defer ss.release()
	if ss.cur.ManualHold == nil && hold == nil {
		return nil
	}
	ss.cur.ManualHold = hold
	return g.Store.Save(ss.cur)
}
