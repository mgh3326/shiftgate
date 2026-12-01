package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/state"
)

var githubSourceRE = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9]+(?:-[A-Za-z0-9]+)*)/([A-Za-z0-9._-]+)$`)

// followStatus returns an empty reason only after every required status passed.
func (g *Gate) followStatus(ctx context.Context, ss *session, digest string) (string, error) {
	cur, svc := ss.cur, ss.svc
	if cached := cur.Gate; cached != nil && cached.Verdict == FollowWaiting && cached.Reason != "" && g.now().Before(cached.CheckedAt.Add(svc.Follow.Recheck.D())) {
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
				reason = g.githubStatus(ctx, source[1]+"/"+repo, info.Revision, svc.Follow.RequireStatus)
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
	endpoint := strings.TrimRight(base, "/") + "/repos/" + repo + "/commits/" + revision + "/status"
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client := http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	wanted := make(map[string]bool)
	for _, name := range required {
		wanted[strings.ToLower(name)] = true
	}
	latest := make(map[string]commitStatus)
	pageURL := endpoint
	for page := 1; ; page++ {
		statuses, more, err := githubStatusPage(ctx, &client, pageURL)
		if err != nil {
			return unreadable
		}
		for _, status := range statuses {
			key := strings.ToLower(status.Context)
			if !wanted[key] {
				continue
			}
			if prev, ok := latest[key]; !ok || status.CreatedAt.After(prev.CreatedAt) {
				latest[key] = status
			}
		}
		if !more || len(latest) == len(wanted) {
			break
		}
		// Use the Link header only to detect another page. Keep the
		// configured API origin and the original repository and revision.
		pageURL = fmt.Sprintf("%s?page=%d", endpoint, page+1)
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

func githubStatusPage(ctx context.Context, client *http.Client, endpoint string) ([]commitStatus, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("GitHub status: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Statuses []commitStatus `json:"statuses"`
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxBody || json.Unmarshal(body, &result) != nil || result.Statuses == nil {
		return nil, false, fmt.Errorf("invalid GitHub status response")
	}
	more := false
	for _, link := range resp.Header.Values("Link") {
		if strings.Contains(link, `rel="next"`) {
			more = true
			break
		}
	}
	return result.Statuses, more, nil
}
