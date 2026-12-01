package deploy

import (
	"context"
	"os"

	"github.com/mgh3326/shiftgate/internal/config"

	"github.com/mgh3326/shiftgate/internal/registry"
	"github.com/mgh3326/shiftgate/internal/state"
)

// Resolver turns image:tag into the digest the registry serves.
type Resolver interface {
	Digest(ctx context.Context, image, tag string, cred *registry.Credentials) (string, error)
}

// Follow outcomes.
const (
	FollowUpToDate = "up_to_date" // the tag already points at the active digest
	FollowHeld     = "held"       // the tag points at a held digest
	FollowDeployed = "deployed"
	FollowWaiting  = "waiting"
)

// FollowResult is what `shiftgate follow` did.
type FollowResult struct {
	Service string      `json:"service"`
	Tag     string      `json:"tag"`
	Digest  string      `json:"digest"`
	Action  string      `json:"action"`
	Reason  string      `json:"reason,omitempty"`
	Hold    *state.Hold `json:"hold,omitempty"`
	Deploy  *Result     `json:"deploy,omitempty"`
}

// holdResults are the aborts that point at the image itself. Anything else
// (pull, Docker, HAProxy, disk, a pre_deploy that could not start, an
// interrupted run) is the host's problem, and the next follow retries.
var holdResults = map[string]bool{"unhealthy": true, "target_not_running": true, "pre_deploy_failed": true}

// Follow resolves svc's image at tag and deploys the digest when it differs
// from the active one. It is a no-op when the digest is active or held. The
// registry is asked before any lock is taken unless a manual hold is set; the decision and the deploy
// run under the service lock, so a concurrent deploy makes it exit 75.
func (g *Gate) Follow(ctx context.Context, name, tag string) (*FollowResult, error) {
	svc, err := g.blueGreen(name)
	if err != nil {
		return nil, err
	}
	if !registry.ValidTag(tag) {
		return nil, fail(CodeUsage, "--tag %q is not a valid image tag", tag)
	}
	g.retryServiceRecords(ctx, svc)
	// Read committed state before consulting the registry, then check again
	// under the service lock so a hold arriving during resolution wins.
	if cur, err := g.Store.Load(name); err == nil && cur.ManualHold != nil {
		if err := g.requirePending(&session{svc: svc, cur: cur}); err != nil {
			return nil, err
		}
		return manualFollowResult(name, tag, cur.ManualHold), nil
	}
	checksStatus := svc.Follow.ChecksStatus()
	if checksStatus && os.Getenv("DOCKER_DEFAULT_PLATFORM") != "" {
		return nil, fail(CodeConfig, "follow.require_status needs DOCKER_DEFAULT_PLATFORM unset: inspection and docker run must select the same image")
	}
	if g.Registry == nil {
		return nil, fail(CodeFailed, "follow: no registry client configured")
	}
	var cred *registry.Credentials
	if svc.RegistryAuthFile != "" {
		if cred, err = registry.LoadCredentials(svc.RegistryAuthFile); err != nil {
			return nil, fail(CodeConfig, "%v", err)
		}
	}
	digest, err := g.Registry.Digest(ctx, svc.Image, tag, cred)
	if err != nil {
		return nil, fail(CodeFailed, "follow %s: resolve %s:%s: %v", name, svc.Image, tag, err)
	}
	if !digestRE.MatchString(digest) {
		return nil, fail(CodeFailed, "follow %s: registry returned %q, not a sha256 digest", name, digest)
	}
	ss, err := g.begin(ctx, name)
	if err != nil {
		return nil, err
	}
	defer g.finishRecorded(ctx, ss, "follow")
	if err := g.requirePending(ss); err != nil {
		return nil, err
	}
	cur := ss.cur
	if cur.ManualHold != nil {
		return manualFollowResult(name, tag, cur.ManualHold), nil
	}
	res := &FollowResult{Service: name, Tag: tag, Digest: digest}
	var hook *config.BeforeDeploy
	if svc.Follow != nil {
		hook = svc.Follow.BeforeDeploy
	}
	upToDate := cur.Active != nil && cur.Active.Digest == digest
	held := cur.Hold != nil && cur.Hold.Digest == digest
	clearGate := cur.Gate != nil && cur.Gate.Digest != digest
	releasedHold := cur.Hold
	saveClearedGate := func() error {
		// Clearing the gate alone must preserve the committed hold.
		cleared := *cur
		cleared.Hold = releasedHold
		if err := g.Store.Save(&cleared); err != nil {
			return fail(CodeFailed, "clear follow gate: %v", err)
		}
		return nil
	}
	if clearGate {
		cur.Gate = nil
		// Keep the committed state intact until an eligible hook succeeds.
		if hook == nil || upToDate || held {
			if err := saveClearedGate(); err != nil {
				return nil, err
			}
		}
	}
	if upToDate {
		res.Action = FollowUpToDate
		return res, nil
	}
	if held {
		res.Action, res.Hold = FollowHeld, cur.Hold
		return res, nil
	}
	logHoldRelease := func() {
		if releasedHold != nil {
			g.logf("%s: %s:%s moved past held %s; releasing the hold", name, svc.Image, tag, short(releasedHold.Digest))
		}
	}
	// A new digest ends the hold when it waits or proceeds to deploy.
	cur.Hold = nil
	if hook == nil {
		logHoldRelease()
	}
	if checksStatus {
		reason, saving, err := g.followStatus(ctx, ss, digest, releasedHold != nil)
		if err != nil {
			// Restore the committed hold only when the status check failed
			// before it wrote anything. A save that failed at its directory
			// sync has already installed the new verdict, and writing the
			// older state again would revive the hold it released.
			if hook != nil && clearGate && !saving {
				if saveErr := saveClearedGate(); saveErr != nil {
					return nil, saveErr
				}
			}
			return nil, err
		}
		if reason != "" {
			if hook != nil {
				logHoldRelease()
			}
			res.Action, res.Reason = FollowWaiting, reason
			return res, nil
		}
	}
	if hook != nil {
		if rc, err := runHostCommand(ctx, hook.Command, hook.Timeout.D(), nil); err != nil {
			return nil, fail(CodeFailed, "follow %s: before_deploy failed (rc %d); not deploying %s this tick", name, rc, short(digest))
		}
		if clearGate {
			if err := saveClearedGate(); err != nil {
				return nil, err
			}
		}
		logHoldRelease()
	}
	dres, err := g.deployLocked(ctx, ss, digest, checksStatus)
	if err != nil {
		if ExitCode(err) == CodeFailed && holdResults[ss.aborted] && ctx.Err() == nil {
			// Do not retry the same failing image (and its pre_deploy) on
			// every follow run; a new push or an explicit deploy clears it.
			cur.Hold = &state.Hold{Digest: digest, Reason: "deploy_failed:" + ss.aborted, OpID: ss.abortedOp, At: g.now()}
			if serr := g.Store.Save(cur); serr != nil {
				g.logf("%s: could not record the hold on %s: %v", name, short(digest), serr)
			}
		}
		return nil, err
	}
	res.Action, res.Deploy = FollowDeployed, dres
	return res, nil
}

func manualFollowResult(name, tag string, hold *state.ManualHold) *FollowResult {
	return &FollowResult{Service: name, Tag: tag, Action: FollowHeld, Reason: "manual: " + hold.Reason}
}
