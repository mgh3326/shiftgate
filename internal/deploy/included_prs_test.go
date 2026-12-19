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
	"testing"

	"github.com/mgh3326/shiftgate/internal/state"
)

func TestBinaryRecordIncludesMergedPullRequestsForComparedCommits(t *testing.T) {
	f := newReleaseFixture(t)
	commits := []string{testCommit, strings.Repeat("a", 40), strings.Repeat("b", 40)}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/owner/repo":
			fmt.Fprint(w, `{"default_branch":"main"}`)
		case "/repos/owner/repo/compare/" + strings.Repeat("1", 40) + "..." + strings.Repeat("2", 40):
			json.NewEncoder(w).Encode(map[string]any{"total_commits": 3, "commits": commitObjects(commits)})
		case "/repos/owner/repo/commits/" + commits[0] + "/pulls":
			fmt.Fprint(w, `[{"number":12,"merged_at":"2026-12-01T00:00:00Z","base":{"ref":"main"}},{"number":99,"merged_at":null,"base":{"ref":"main"}}]`)
		case "/repos/owner/repo/commits/" + commits[1] + "/pulls":
			fmt.Fprint(w, `[{"number":7,"merged_at":"2026-12-02T00:00:00Z","base":{"ref":"main"}},{"number":12,"merged_at":"2026-12-01T00:00:00Z","base":{"ref":"main"}},{"number":8,"merged_at":"2026-12-02T00:00:00Z","base":{"ref":"develop"}}]`)
		case "/repos/owner/repo/commits/" + commits[2] + "/pulls":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected GitHub request: %s", req.URL)
			http.NotFound(w, req)
		}
	}))
	defer api.Close()
	f.gate.GitHubBaseURL = api.URL

	previous, head := strings.Repeat("1", 40), strings.Repeat("2", 40)
	payload, err := (&binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool")}).binaryRecordPayload(
		context.Background(), &state.BinaryIntent{Op: "follow", Tag: "v1.1.0", Previous: &state.BinaryRelease{Tag: "v1.0.0", Commit: &previous}, Candidate: state.BinaryRelease{Tag: "v1.1.0", Commit: &head}}, "success", "", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	var record deployRecord
	if err := json.Unmarshal(payload, &record); err != nil {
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
		wantReason string
	}{
		{name: "GitHub 500", previous: stringPointer(strings.Repeat("1", 40)), status: http.StatusInternalServerError, wantReason: "repository read failed"},
		{name: "truncated compare", previous: stringPointer(strings.Repeat("1", 40)), truncated: true, wantReason: "compare response truncated"},
		{name: "unknown previous commit", wantReason: "previous commit unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				switch req.URL.Path {
				case "/repos/owner/repo":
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
			var log bytes.Buffer
			f.gate.Log = &log
			head := strings.Repeat("2", 40)
			var previous *state.BinaryRelease
			if tc.previous != nil {
				previous = &state.BinaryRelease{Tag: "v1.0.0", Commit: tc.previous}
			}
			payload, err := (&binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool")}).binaryRecordPayload(
				context.Background(), &state.BinaryIntent{Op: "follow", Tag: "v1.1.0", Previous: previous, Candidate: state.BinaryRelease{Tag: "v1.1.0", Commit: &head}}, "success", "", "",
			)
			if err != nil {
				t.Fatal(err)
			}
			var record deployRecord
			if err := json.Unmarshal(payload, &record); err != nil {
				t.Fatal(err)
			}
			if len(record.IncludedPRs) != 0 {
				t.Fatalf("included_prs=%v, want empty", record.IncludedPRs)
			}
			if got := strings.Count(log.String(), "included_prs unavailable:"); got != 1 || !strings.Contains(log.String(), tc.wantReason) {
				t.Fatalf("log=%q, want one line naming %q", log.String(), tc.wantReason)
			}
		})
	}
}

func TestBinaryRecordRollbackHasNoIncludedPRs(t *testing.T) {
	f := newReleaseFixture(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("rollback made GitHub request: %s", req.URL)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer api.Close()
	f.gate.GitHubBaseURL = api.URL
	previous, head := strings.Repeat("2", 40), strings.Repeat("1", 40)
	payload, err := (&binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool")}).binaryRecordPayload(
		context.Background(), &state.BinaryIntent{Op: "rollback", Tag: "v1.0.0", Previous: &state.BinaryRelease{Tag: "v1.1.0", Commit: &previous}, Candidate: state.BinaryRelease{Tag: "v1.0.0", Commit: &head}}, "success", "", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	var record deployRecord
	if err := json.Unmarshal(payload, &record); err != nil {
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
