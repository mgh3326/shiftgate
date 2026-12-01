package deploy_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mgh3326/shiftgate/internal/deploy"
	"github.com/mgh3326/shiftgate/internal/docker"
)

// statusJSON renders one combined-status response: items are "context:state".
func statusJSON(sha string, total int, items ...string) string {
	statuses := make([]string, 0, len(items))
	for _, item := range items {
		name, state, _ := strings.Cut(item, ":")
		statuses = append(statuses, fmt.Sprintf(`{"context":%q,"state":%q}`, name, state))
	}
	return fmt.Sprintf(`{"sha":%q,"total_count":%d,"statuses":[%s]}`, sha, total, strings.Join(statuses, ","))
}

// fillers are n unrelated successful contexts.
func fillers(page, n int) []string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf("other-%d-%d:success", page, i)
	}
	return items
}

// pagedStatuses serves pages[n] for ?page=n (page 1 when absent) and returns
// the page numbers requested. A page that is not served is a 404.
func pagedStatuses(t *testing.T, h *harness, pages map[int]string) func() []int {
	t.Helper()
	var mu sync.Mutex
	var asked []int
	followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		page := 1
		if v := q.Get("page"); v != "" {
			page, _ = strconv.Atoi(v)
		}
		if q.Get("per_page") != "100" || !strings.HasPrefix(r.Host, "127.0.0.1") {
			t.Errorf("unexpected request %s from host %q", r.URL, r.Host)
		}
		mu.Lock()
		asked = append(asked, page)
		mu.Unlock()
		body, ok := pages[page]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	return func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), asked...)
	}
}

func assertPages(t *testing.T, got func() []int, want ...int) {
	t.Helper()
	if fmt.Sprint(got()) != fmt.Sprint(want) {
		t.Fatalf("pages requested = %v, want %v", got(), want)
	}
}

// F1: every required context is on the first response; nothing else is read
// even though total_count says more statuses exist.
func TestFollowStatusPagesF1FirstResponseHoldsEverything(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	asked := pagedStatuses(t, h, map[int]string{
		1: statusJSON(revision1, 250, append(fillers(1, 98), "deploy-ok:success", "lint:success")...),
	})
	reg.push("main", digest(1))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed {
		t.Fatalf("follow = %+v, %v", r, err)
	}
	assertPages(t, asked, 1)
}

// F2: a context is missing but total_count shows the first response was the
// whole list; one request, waiting.
func TestFollowStatusPagesF2CompleteListWaits(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	asked := pagedStatuses(t, h, map[int]string{
		1: statusJSON(revision1, 2, "deploy-ok:success", "other:success"),
	})
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_pending:lint")
	assertPages(t, asked, 1)
}

// F3: a required context past the first 100 is read from later pages and
// judged like one on page 1.
func TestFollowStatusPagesF3ReadsLaterPages(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pages   map[int]string
		pending string // wanted waiting reason; empty means deployed
		want    []int
	}{
		{"found on page 3 passes", map[int]string{
			1: statusJSON(revision1, 250, append(fillers(1, 99), "deploy-ok:success")...),
			2: statusJSON(revision1, 250, fillers(2, 100)...),
			3: statusJSON(revision1, 250, append(fillers(3, 49), "lint:success")...),
		}, "", []int{1, 2, 3}},
		{"found on page 2 fails", map[int]string{
			1: statusJSON(revision1, 150, append(fillers(1, 99), "deploy-ok:success")...),
			2: statusJSON(revision1, 150, append(fillers(2, 49), "lint:failure")...),
		}, "status_failed:lint", []int{1, 2}},
		{"found on page 2 pending", map[int]string{
			1: statusJSON(revision1, 150, append(fillers(1, 99), "deploy-ok:success")...),
			2: statusJSON(revision1, 150, append(fillers(2, 49), "LINT:pending")...),
		}, "status_pending:lint", []int{1, 2}},
		{"list ends without it", map[int]string{
			1: statusJSON(revision1, 150, append(fillers(1, 99), "deploy-ok:success")...),
			2: statusJSON(revision1, 150, fillers(2, 50)...),
		}, "status_pending:lint", []int{1, 2}},
		{"tenth page still read", map[int]string{
			1:  statusJSON(revision1, 1000, append(fillers(1, 99), "deploy-ok:success")...),
			2:  statusJSON(revision1, 1000, fillers(2, 100)...),
			3:  statusJSON(revision1, 1000, fillers(3, 100)...),
			4:  statusJSON(revision1, 1000, fillers(4, 100)...),
			5:  statusJSON(revision1, 1000, fillers(5, 100)...),
			6:  statusJSON(revision1, 1000, fillers(6, 100)...),
			7:  statusJSON(revision1, 1000, fillers(7, 100)...),
			8:  statusJSON(revision1, 1000, fillers(8, 100)...),
			9:  statusJSON(revision1, 1000, fillers(9, 100)...),
			10: statusJSON(revision1, 1000, append(fillers(10, 99), "lint:success")...),
		}, "", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			reg := withRegistry(t, h)
			asked := pagedStatuses(t, h, tc.pages)
			reg.push("main", digest(1))
			if tc.pending == "" {
				if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed {
					t.Fatalf("follow = %+v, %v", r, err)
				}
			} else {
				checkWaiting(t, h, tc.pending)
			}
			assertPages(t, asked, tc.want...)
		})
	}
}

// F4: an unreadable page, or one that disagrees with page 1, gives no verdict
// at all, even when page 1 alone would have failed a context.
func TestFollowStatusPagesF4UnreadablePage(t *testing.T) {
	page1 := statusJSON(revision1, 150, append(fillers(1, 98), "deploy-ok:failure", "lint-other:success")...)
	for _, tc := range []struct{ name, page2 string }{
		{"missing page", ""},
		{"bad JSON", `{"statuses":`},
		{"different sha", statusJSON("2222222222222222222222222222222222222222", 150, "lint:success")},
		{"different total_count", statusJSON(revision1, 151, "lint:success")},
		{"empty page while more remain", statusJSON(revision1, 150)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			reg := withRegistry(t, h)
			pages := map[int]string{1: page1}
			if tc.page2 != "" {
				pages[2] = tc.page2
			}
			asked := pagedStatuses(t, h, pages)
			reg.push("main", digest(1))
			checkWaiting(t, h, "status_unreadable")
			assertPages(t, asked, 1, 2)
		})
	}
}

// F5: ten pages without the context while more remain is unreadable.
func TestFollowStatusPagesF5PageLimit(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	pages := map[int]string{1: statusJSON(revision1, 5000, append(fillers(1, 99), "deploy-ok:success")...)}
	for page := 2; page <= 11; page++ {
		pages[page] = statusJSON(revision1, 5000, fillers(page, 100)...)
	}
	asked := pagedStatuses(t, h, pages)
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_unreadable")
	assertPages(t, asked, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
}
