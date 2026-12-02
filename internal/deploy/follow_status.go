package deploy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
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

// maxStatusPages bounds the pages read for one commit.
const maxStatusPages = 10

// statusPage is one response of the combined commit status.
type statusPage struct {
	SHA        string         `json:"sha"`
	TotalCount int            `json:"total_count"`
	Statuses   []commitStatus `json:"statuses"`
}

// githubCommitStatus judges the required contexts of ref. It reads page 1
// (per_page=100) and fetches further pages only while a required context has
// not been seen and total_count says more statuses exist. Every page comes
// from the configured API origin (links in the response are never followed),
// must be readable, and must agree with page 1 on sha and total_count;
// otherwise nothing is judged and the reason is status_unreadable.
func (g *Gate) githubCommitStatus(ctx context.Context, repo, revision string, required []string) (commit, reason string) {
	const unreadable = "status_unreadable"
	base := g.GitHubBaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	endpoint := strings.TrimRight(base, "/") + "/repos/" + repo + "/commits/" + revision + "/status?per_page=100"
	client := http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	latest := make(map[string]commitStatus)
	var first statusPage
	returned := 0
	for page := 1; ; page++ {
		url := endpoint
		if page > 1 {
			url += "&page=" + strconv.Itoa(page)
		}
		got, ok := readStatusPage(ctx, &client, url)
		if !ok {
			return "", unreadable
		}
		if page == 1 {
			first = got
		} else if got.SHA != first.SHA || got.TotalCount != first.TotalCount {
			return "", unreadable
		}
		returned += len(got.Statuses)
		for _, status := range got.Statuses {
			key := strings.ToLower(status.Context)
			if prev, ok := latest[key]; !ok || status.CreatedAt.After(prev.CreatedAt) {
				latest[key] = status
			}
		}
		if allSeen(latest, required) || first.TotalCount <= returned {
			break
		}
		if page == maxStatusPages || len(got.Statuses) == 0 {
			return "", unreadable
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
			return first.SHA, "status_failed:" + name
		case status.State != "success":
			return "", unreadable
		}
	}
	return first.SHA, pending
}

func allSeen(latest map[string]commitStatus, required []string) bool {
	for _, name := range required {
		if _, ok := latest[strings.ToLower(name)]; !ok {
			return false
		}
	}
	return true
}

// readStatusPage reads one response, at most 1 MiB, without following redirects.
func readStatusPage(ctx context.Context, client *http.Client, url string) (statusPage, bool) {
	var result statusPage
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return result, false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return result, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, false
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, &result) != nil || result.Statuses == nil {
		return result, false
	}
	return result, true
}
