package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/state"
)

var errGitHubRequestBudget = errors.New("GitHub request budget exhausted")

const (
	comparePageSize   = 100
	pullMaxPages      = 10
	githubReadLimit   = 1 << 20
	lookupMaxRequests = 45 // Leave at least 15 of the 60 anonymous requests for deploy gates.
	lookupRateReserve = 15
)

type githubRepository struct {
	DefaultBranch string `json:"default_branch"`
}

type githubCompare struct {
	TotalCommits *int `json:"total_commits"`
	Commits      []struct {
		SHA string `json:"sha"`
	} `json:"commits"`
}

type githubPull struct {
	Number         int        `json:"number"`
	Merged         *time.Time `json:"merged_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Base           struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type githubRequestBudget struct {
	remainingRequests int
	rateRemaining     int
}

func newGitHubRequestBudget() *githubRequestBudget {
	return &githubRequestBudget{remainingRequests: lookupMaxRequests, rateRemaining: -1}
}

// includedPRs finds merged pull requests represented by commits between the
// previously installed release and this release. An error reason is safe to
// log: it contains no response body, request URL, or credential.
func (r *binaryRun) includedPRs(ctx context.Context, previous *state.BinaryRelease, head *string) ([]string, string) {
	if previous == nil || previous.Commit == nil || *previous.Commit == "" {
		return nil, "previous commit unknown"
	}
	if head == nil || *head == "" {
		return nil, "head commit unknown"
	}
	baseSHA := *previous.Commit
	headSHA := *head
	if !revisionRE.MatchString(baseSHA) || !revisionRE.MatchString(headSHA) {
		return nil, "invalid release commit"
	}

	baseURL := r.GitHubBaseURL
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	client := http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	budget := newGitHubRequestBudget()
	var repo githubRepository
	if err := githubGetJSON(ctx, &client, baseURL+"/repos/"+r.bin.GitHub, &repo, budget); err != nil {
		return nil, "repository read failed"
	}
	if repo.DefaultBranch == "" {
		return nil, "default branch missing"
	}

	commits, reason := r.githubCompareCommits(ctx, &client, baseURL, baseSHA, headSHA, budget)
	if reason != "" {
		return nil, reason
	}
	pulls := make(map[int]struct{})
	commitSet := make(map[string]struct{}, len(commits))
	for _, sha := range commits {
		commitSet[sha] = struct{}{}
	}
	for _, sha := range commits {
		for page := 1; page <= pullMaxPages; page++ {
			var associated []githubPull
			path := fmt.Sprintf("%s/repos/%s/commits/%s/pulls?per_page=100&page=%d", baseURL, r.bin.GitHub, url.PathEscape(sha), page)
			if err := githubGetJSON(ctx, &client, path, &associated, budget); err != nil {
				if errors.Is(err, errGitHubRequestBudget) {
					return nil, "GitHub request budget exhausted"
				}
				return nil, "commit pull request read failed"
			}
			if associated == nil {
				return nil, "commit pull request response invalid"
			}
			for _, pull := range associated {
				_, mergeCommitIncluded := commitSet[pull.MergeCommitSHA]
				if pull.Number > 0 && pull.Merged != nil && mergeCommitIncluded && pull.Base.Ref == repo.DefaultBranch {
					pulls[pull.Number] = struct{}{}
				}
			}
			if len(associated) < 100 {
				break
			}
			if page == pullMaxPages {
				return nil, "commit pull request response truncated"
			}
		}
	}

	urls := make([]string, 0, len(pulls))
	for number := range pulls {
		urls = append(urls, "https://github.com/"+r.bin.GitHub+"/pull/"+strconv.Itoa(number))
	}
	slices.Sort(urls)
	return urls, ""
}

func (r *binaryRun) githubCompareCommits(ctx context.Context, client *http.Client, baseURL, baseSHA, headSHA string, budget *githubRequestBudget) ([]string, string) {
	var total int
	commits := make([]string, 0)
	seen := make(map[string]struct{})
	for page := 1; ; page++ {
		path := fmt.Sprintf("%s/repos/%s/compare/%s...%s?per_page=%d&page=%d", baseURL, r.bin.GitHub, baseSHA, headSHA, comparePageSize, page)
		var compare githubCompare
		if err := githubGetJSON(ctx, client, path, &compare, budget); err != nil {
			if errors.Is(err, errGitHubRequestBudget) {
				return nil, "GitHub request budget exhausted"
			}
			return nil, "compare read failed"
		}
		if page == 1 {
			if compare.TotalCommits == nil || compare.Commits == nil {
				return nil, "compare response invalid"
			}
			total = *compare.TotalCommits
			if total < 0 {
				return nil, "compare response invalid"
			}
		} else if compare.TotalCommits == nil || *compare.TotalCommits != total || compare.Commits == nil {
			return nil, "compare response changed between pages"
		}
		for _, commit := range compare.Commits {
			if !revisionRE.MatchString(commit.SHA) {
				return nil, "compare response invalid"
			}
			if _, exists := seen[commit.SHA]; exists {
				return nil, "compare response truncated"
			}
			seen[commit.SHA] = struct{}{}
			commits = append(commits, commit.SHA)
		}
		if len(commits) > total {
			return nil, "compare response invalid"
		}
		if len(commits) == total {
			return commits, ""
		}
		if len(compare.Commits) == 0 {
			return nil, "compare response truncated"
		}
	}
}

func githubGetJSON(ctx context.Context, client *http.Client, endpoint string, out any, budgets ...*githubRequestBudget) error {
	var budget *githubRequestBudget
	if len(budgets) != 0 {
		budget = budgets[0]
		if budget.remainingRequests <= 0 || (budget.rateRemaining >= 0 && budget.rateRemaining <= lookupRateReserve) {
			return errGitHubRequestBudget
		}
		budget.remainingRequests--
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if budget != nil {
		if remaining, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); err == nil {
			budget.rateRemaining = remaining
		}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, githubReadLimit+1))
	if err != nil {
		return err
	}
	if len(body) > githubReadLimit {
		return fmt.Errorf("GitHub response exceeded size limit")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return err
	}
	return nil
}
