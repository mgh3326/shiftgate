package deploy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

// followStatus returns an empty reason only after every required status passed.
// saving reports that a state save was attempted: a save that fails at its
// directory sync has already renamed the new file into place, so the caller
// must not write older state over it.
func (g *Gate) followStatus(ctx context.Context, ss *session, digest string, releaseHold bool) (reason string, saving bool, err error) {
	cur, svc := ss.cur, ss.svc
	if cached := cur.Gate; cached != nil && g.freshWaiting(cached.Verdict, cached.Reason, cached.CheckedAt, svc.Follow.Recheck.D()) {
		if releaseHold {
			if err := g.Store.Save(cur); err != nil {
				return "", true, fail(CodeFailed, "release follow hold: %v", err)
			}
		}
		return cached.Reason, false, nil
	}

	ref := svc.Image + "@" + digest
	if err := g.Docker.Pull(ctx, ref); err != nil {
		return "", false, fail(CodeFailed, "follow %s: pull %s: %v", svc.Name, ref, err)
	}
	info, err := g.Docker.ImageInfo(ctx, ref)
	if err != nil {
		return "", false, fail(CodeFailed, "follow %s: inspect %s: %v", svc.Name, ref, err)
	}

	reason = "no_revision"
	if revisionRE.MatchString(info.Revision) {
		reason = "no_source"
		source, github := strings.CutPrefix(info.Source, "https://github.com/")
		repo := strings.TrimSuffix(source, ".git")
		if github && config.ValidGitHubRepo(repo) {
			reason = "source_mismatch"
			if strings.EqualFold(repo, svc.Follow.GitHub) {
				reason = g.githubStatus(ctx, svc.Follow.GitHub, info.Revision, svc.Follow.RequireStatus)
			}
		}
	}
	if reason == "" {
		return "", false, nil
	}
	cur.Gate = &state.FollowGate{Digest: digest, Verdict: FollowWaiting, Reason: reason, CheckedAt: g.now()}
	if err := g.Store.Save(cur); err != nil {
		return "", true, fail(CodeFailed, "write follow gate: %v", err)
	}
	return reason, true, nil
}

type commitStatus struct {
	Context   string    `json:"context"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

func (g *Gate) freshWaiting(verdict, reason string, checkedAt time.Time, recheck time.Duration) bool {
	return verdict == FollowWaiting && reason != "" && g.now().Before(checkedAt.Add(recheck))
}

func (g *Gate) githubStatus(ctx context.Context, repo, revision string, required []string) string {
	_, reason := g.githubCommitStatus(ctx, repo, revision, required)
	return reason
}

func (g *Gate) githubCommitStatus(ctx context.Context, repo, revision string, required []string) (commit, reason string) {
	const unreadable = "status_unreadable"
	base := g.GitHubBaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	// GitHub's numbered pages can change between requests. Require every
	// context in one response and request the largest supported page.
	endpoint := strings.TrimRight(base, "/") + "/repos/" + repo + "/commits/" + revision + "/status?per_page=100"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", unreadable
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	client := http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", unreadable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", unreadable
	}
	var result struct {
		SHA      string         `json:"sha"`
		Statuses []commitStatus `json:"statuses"`
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, &result) != nil || result.Statuses == nil {
		return "", unreadable
	}
	latest := make(map[string]commitStatus)
	for _, status := range result.Statuses {
		key := strings.ToLower(status.Context)
		if prev, ok := latest[key]; !ok || status.CreatedAt.After(prev.CreatedAt) {
			latest[key] = status
		}
	}
	var pending string
	for _, name := range required {
		status, found := latest[strings.ToLower(name)]
		switch {
		case !found || status.State == "pending":
			if pending == "" {
				pending = "status_pending:" + name
			}
		case status.State == "failure" || status.State == "error":
			return result.SHA, "status_failed:" + name
		case status.State != "success":
			return "", unreadable
		}
	}
	return result.SHA, pending
}
