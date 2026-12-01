package deploy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/state"
)

var githubSourceRE = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9]+(?:-[A-Za-z0-9]+)*)/([A-Za-z0-9._-]+)$`)

// followStatus returns an empty reason only after every required status passed.
func (g *Gate) followStatus(ctx context.Context, ss *session, digest string, releaseHold bool) (string, error) {
	cur, svc := ss.cur, ss.svc
	if cached := cur.Gate; cached != nil && cached.Verdict == FollowWaiting && cached.Reason != "" && g.now().Before(cached.CheckedAt.Add(svc.Follow.Recheck.D())) {
		if releaseHold {
			if err := g.Store.Save(cur); err != nil {
				return "", fail(CodeFailed, "release follow hold: %v", err)
			}
		}
		return cached.Reason, nil
	}

	ref := svc.Image + "@" + digest
	if err := g.Docker.Pull(ctx, ref); err != nil {
		return "", fail(CodeFailed, "follow %s: pull %s: %v", svc.Name, ref, err)
	}
	info, err := g.Docker.ImageInfo(ctx, ref)
	if err != nil {
		return "", fail(CodeFailed, "follow %s: inspect %s: %v", svc.Name, ref, err)
	}

	reason := "no_revision"
	if revisionRE.MatchString(info.Revision) {
		reason = "no_source"
		if source := githubSourceRE.FindStringSubmatch(info.Source); source != nil {
			repo := strings.TrimSuffix(source[2], ".git")
			if repo != "" && repo != "." && repo != ".." {
				reason = "source_mismatch"
				if strings.EqualFold(source[1]+"/"+repo, svc.Follow.GitHub) {
					reason = g.githubStatus(ctx, svc.Follow.GitHub, info.Revision, svc.Follow.RequireStatus)
				}
			}
		}
	}
	if reason == "" {
		return "", nil
	}
	cur.Gate = &state.FollowGate{Digest: digest, Verdict: FollowWaiting, Reason: reason, CheckedAt: g.now()}
	if err := g.Store.Save(cur); err != nil {
		return "", fail(CodeFailed, "write follow gate: %v", err)
	}
	return reason, nil
}

type commitStatus struct {
	Context   string    `json:"context"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

func (g *Gate) githubStatus(ctx context.Context, repo, revision string, required []string) string {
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
		return unreadable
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
		return unreadable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return unreadable
	}
	var result struct {
		Statuses []commitStatus `json:"statuses"`
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, &result) != nil || result.Statuses == nil {
		return unreadable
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
			return "status_failed:" + name
		case status.State != "success":
			return unreadable
		}
	}
	return pending
}
