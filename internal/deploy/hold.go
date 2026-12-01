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
		r, lock, err := g.beginBinary(name)
		if err != nil {
			return err
		}
		defer lock.Unlock()
		pendingOp := ""
		if r.cur.Pending != nil {
			pendingOp = r.cur.Pending.OpID
		}
		r.retryRecords(ctx, name, pendingOp, lock.File())
		if r.cur.ManualHold == nil && hold == nil {
			return nil
		}
		r.cur.ManualHold = hold
		return r.save()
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
