package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

func TestBinaryRecordIncludesMergedPullRequestsForComparedCommits(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	initIncludedPRState(t, f)
	commits := []string{testCommit, strings.Repeat("a", 40), strings.Repeat("b", 40)}
	previous, head := strings.Repeat("1", 40), strings.Repeat("2", 40)
	p := &state.BinaryIntent{OpID: "0123456789abcdef", Op: "follow", Tag: "v1.1.0", Phase: state.BinaryFinalizing,
		InstallPath: f.path, Previous: &state.BinaryRelease{Tag: "v1.0.0", Commit: &previous}, Candidate: state.BinaryRelease{Tag: "v1.1.0", Commit: &head}}
	run := &binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool"), cur: f.state(), path: f.path}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/owner/repo":
			stored, err := f.gate.Store.LoadBinary("tool")
			if err != nil || stored.Pending == nil || stored.Pending.Phase != state.BinaryFinalizing || len(stored.Pending.Record) == 0 {
				t.Errorf("lookup began before finalizing record was durable: pending=%+v err=%v", stored.Pending, err)
			}
			fmt.Fprint(w, `{"default_branch":"main"}`)
		case "/repos/owner/repo/compare/" + strings.Repeat("1", 40) + "..." + strings.Repeat("2", 40):
			json.NewEncoder(w).Encode(map[string]any{"total_commits": 3, "commits": commitObjects(commits)})
		case "/repos/owner/repo/commits/" + commits[0] + "/pulls":
			fmt.Fprintf(w, `[{"number":12,"merged_at":"2026-12-01T00:00:00Z","merge_commit_sha":%q,"base":{"ref":"main"}},{"number":18,"merged_at":"2026-12-01T00:00:00Z","merge_commit_sha":%q,"base":{"ref":"main"}},{"number":99,"merged_at":null,"merge_commit_sha":%q,"base":{"ref":"main"}}]`, commits[0], strings.Repeat("c", 40), commits[0])
		case "/repos/owner/repo/commits/" + commits[1] + "/pulls":
			fmt.Fprintf(w, `[{"number":7,"merged_at":"2026-12-02T00:00:00Z","merge_commit_sha":%q,"base":{"ref":"main"}},{"number":12,"merged_at":"2026-12-01T00:00:00Z","merge_commit_sha":%q,"base":{"ref":"main"}},{"number":8,"merged_at":"2026-12-02T00:00:00Z","merge_commit_sha":%q,"base":{"ref":"develop"}}]`, commits[1], commits[0], commits[1])
		case "/repos/owner/repo/commits/" + commits[2] + "/pulls":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected GitHub request: %s", req.URL)
			http.NotFound(w, req)
		}
	}))
	defer api.Close()
	f.gate.GitHubBaseURL = api.URL
	if err := run.prepareRecord(context.Background(), p, "success", "", "", ""); err != nil {
		t.Fatal(err)
	}
	var record deployRecord
	if err := json.Unmarshal(p.Record, &record); err != nil {
		t.Fatal(err)
	}
	want := []string{"https://github.com/owner/repo/pull/12", "https://github.com/owner/repo/pull/7"}
	if !reflect.DeepEqual(record.IncludedPRs, want) {
		t.Fatalf("included_prs=%v, want %v", record.IncludedPRs, want)
	}
}

func TestBinaryRecordIncludedPRLookupFailsSoft(t *testing.T) {
	tests := []struct {
		name       string
		previous   *string
		status     int
		truncated  bool
		lowBudget  bool
		wantReason string
	}{
		{name: "GitHub 500", previous: stringPointer(strings.Repeat("1", 40)), status: http.StatusInternalServerError, wantReason: "repository read failed"},
		{name: "truncated compare", previous: stringPointer(strings.Repeat("1", 40)), truncated: true, wantReason: "compare response truncated"},
		{name: "rate reserve", previous: stringPointer(strings.Repeat("1", 40)), lowBudget: true, wantReason: "GitHub request budget exhausted"},
		{name: "unknown previous commit", wantReason: "previous commit unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			var requests atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests.Add(1)
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				switch req.URL.Path {
				case "/repos/owner/repo":
					if tc.lowBudget {
						w.Header().Set("X-RateLimit-Remaining", "15")
					}
					fmt.Fprint(w, `{"default_branch":"main"}`)
				default:
					if tc.truncated {
						page, _ := strconv.Atoi(req.URL.Query().Get("page"))
						if page == 0 {
							page = 1
						}
						count := 100
						if page == 3 {
							count = 50
						} else if page > 3 {
							count = 0
						}
						commits := make([]map[string]string, count)
						for i := range commits {
							index := (page-1)*100 + i + 1
							commits[i] = map[string]string{"sha": fmt.Sprintf("%040x", index)}
						}
						json.NewEncoder(w).Encode(map[string]any{"total_commits": 251, "commits": commits})
						return
					}
					http.NotFound(w, req)
				}
			}))
			defer api.Close()
			f.gate.GitHubBaseURL = api.URL
			f.old()
			initIncludedPRState(t, f)
			var log bytes.Buffer
			f.gate.Log = &log
			head := strings.Repeat("2", 40)
			var previous *state.BinaryRelease
			if tc.previous != nil {
				previous = &state.BinaryRelease{Tag: "v1.0.0", Commit: tc.previous}
			}
			p := &state.BinaryIntent{OpID: "0123456789abcdef", Op: "follow", Tag: "v1.1.0", Phase: state.BinaryFinalizing,
				InstallPath: f.path, Previous: previous, Candidate: state.BinaryRelease{Tag: "v1.1.0", Commit: &head}}
			run := &binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool"), cur: f.state(), path: f.path}
			if err := run.prepareRecord(context.Background(), p, "success", "", "", ""); err != nil {
				t.Fatal(err)
			}
			var record deployRecord
			if err := json.Unmarshal(p.Record, &record); err != nil {
				t.Fatal(err)
			}
			if len(record.IncludedPRs) != 0 {
				t.Fatalf("included_prs=%v, want empty", record.IncludedPRs)
			}
			if got := strings.Count(log.String(), "included_prs unavailable:"); got != 1 || !strings.Contains(log.String(), tc.wantReason) {
				t.Fatalf("log=%q, want one line naming %q", log.String(), tc.wantReason)
			}
			if tc.lowBudget && requests.Load() != 1 {
				t.Fatalf("optional lookup made %d requests with only the reserved quota remaining", requests.Load())
			}
		})
	}
}

func TestGitHubComparePaginatesPastThreePages(t *testing.T) {
	f := newReleaseFixture(t)
	const total = 325
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		start := (page - 1) * 100
		end := min(start+100, total)
		shas := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			shas = append(shas, fmt.Sprintf("%040x", i+1))
		}
		json.NewEncoder(w).Encode(map[string]any{"total_commits": total, "commits": commitObjects(shas)})
	}))
	defer api.Close()
	run := &binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool")}
	commits, reason := run.githubCompareCommits(context.Background(), &http.Client{}, api.URL, strings.Repeat("1", 40), strings.Repeat("2", 40), newGitHubRequestBudget())
	if reason != "" || len(commits) != total || requests.Load() != 4 {
		t.Fatalf("compare pages returned %d commits in %d requests, reason=%q", len(commits), requests.Load(), reason)
	}
}

func initIncludedPRState(t *testing.T, f *releaseFixture) {
	t.Helper()
	if err := f.gate.Store.SaveBinary("tool", &state.BinaryState{}); err != nil {
		t.Fatal(err)
	}
}

func TestBinaryRecordRequestBudgetFailsSoftBeforeExhaustingDeployQuota(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	initIncludedPRState(t, f)
	var requests atomic.Int32
	shas := make([]string, 57)
	for i := range shas {
		shas[i] = fmt.Sprintf("%040x", i+1)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		switch {
		case req.URL.Path == "/repos/owner/repo":
			fmt.Fprint(w, `{"default_branch":"main"}`)
		case strings.Contains(req.URL.Path, "/compare/"):
			json.NewEncoder(w).Encode(map[string]any{"total_commits": len(shas), "commits": commitObjects(shas)})
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer api.Close()
	f.gate.GitHubBaseURL = api.URL
	var log bytes.Buffer
	f.gate.Log = &log
	previous, head := strings.Repeat("1", 40), strings.Repeat("2", 40)
	p := &state.BinaryIntent{OpID: "0123456789abcdef", Op: "follow", Tag: "v1.1.0", Phase: state.BinaryFinalizing,
		InstallPath: f.path, Previous: &state.BinaryRelease{Tag: "v1.0.0", Commit: &previous}, Candidate: state.BinaryRelease{Tag: "v1.1.0", Commit: &head}}
	run := &binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool"), cur: f.state(), path: f.path}
	if err := run.prepareRecord(context.Background(), p, "success", "", "", ""); err != nil {
		t.Fatal(err)
	}
	var record deployRecord
	if err := json.Unmarshal(p.Record, &record); err != nil {
		t.Fatal(err)
	}
	if len(record.IncludedPRs) != 0 || requests.Load() > lookupMaxRequests || !strings.Contains(log.String(), "GitHub request budget exhausted") {
		t.Fatalf("included_prs=%v requests=%d log=%q", record.IncludedPRs, requests.Load(), log.String())
	}
}

func TestBinaryRecordLookupAndDeliveryShareDeadline(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	initIncludedPRState(t, f)
	budget := config.Duration(time.Minute)
	f.gate.Cfg.Record.Timeout = &budget
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer api.Close()
	f.gate.GitHubBaseURL = api.URL
	previous, head := strings.Repeat("1", 40), strings.Repeat("2", 40)
	p := &state.BinaryIntent{OpID: "0123456789abcdef", Op: "follow", Tag: "v1.1.0", Phase: state.BinaryFinalizing,
		InstallPath: f.path, Previous: &state.BinaryRelease{Tag: "v1.0.0", Commit: &previous}, Candidate: state.BinaryRelease{Tag: "v1.1.0", Commit: &head}}
	var deadlines []time.Time
	run := &binaryRun{
		Gate: f.gate, bin: f.gate.Cfg.Binary("tool"), cur: f.state(), path: f.path,
		withDeadline: func(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
			deadlines = append(deadlines, deadline)
			return context.WithDeadline(ctx, deadline)
		},
	}
	if err := run.prepareRecord(context.Background(), p, "success", "", "", ""); err != nil {
		t.Fatal(err)
	}
	deliveryCtx, cancel := run.recordContext(context.Background())
	defer cancel()
	deadline, ok := deliveryCtx.Deadline()
	if !ok || !deadline.Equal(run.recordDeadline) || len(deadlines) != 2 || !deadlines[0].Equal(run.recordDeadline) || !deadlines[1].Equal(run.recordDeadline) || requests.Load() != 1 {
		t.Fatalf("lookup and delivery did not share the record deadline: deadline=%v shared=%v calls=%v requests=%d", deadline, run.recordDeadline, deadlines, requests.Load())
	}
}

func TestBinaryRecordRollbackHasNoIncludedPRs(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	initIncludedPRState(t, f)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("rollback made GitHub request: %s", req.URL)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer api.Close()
	f.gate.GitHubBaseURL = api.URL
	previous, head := strings.Repeat("2", 40), strings.Repeat("1", 40)
	p := &state.BinaryIntent{OpID: "0123456789abcdef", Op: "rollback", Tag: "v1.0.0", Phase: state.BinaryFinalizing,
		InstallPath: f.path, Previous: &state.BinaryRelease{Tag: "v1.1.0", Commit: &previous}, Candidate: state.BinaryRelease{Tag: "v1.0.0", Commit: &head}}
	run := &binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool"), cur: f.state(), path: f.path}
	if err := run.prepareRecord(context.Background(), p, "success", "", "", ""); err != nil {
		t.Fatal(err)
	}
	var record deployRecord
	if err := json.Unmarshal(p.Record, &record); err != nil {
		t.Fatal(err)
	}
	if len(record.IncludedPRs) != 0 {
		t.Fatalf("included_prs=%v, want empty", record.IncludedPRs)
	}
}

func commitObjects(shas []string) []map[string]string {
	commits := make([]map[string]string, len(shas))
	for i, sha := range shas {
		commits[i] = map[string]string{"sha": sha}
	}
	return commits
}

func stringPointer(value string) *string { return &value }
