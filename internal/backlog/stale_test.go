package backlog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edisoncode/ai-shed/internal/config"
)

// fakeIssues is a fake gh for a repository's issue list. Like GitHub on a
// busy queue, it answers 502 to a list that asks for bodies or comments.
type fakeIssues struct {
	mu        sync.Mutex
	updated   map[int]string // updatedAt by issue number
	down      bool           // every read fails, as when GitHub is down
	listCalls [][]string
	viewed    []int // issues whose body was read
	comments  []int // issues whose comments were read
}

func (f *fakeIssues) exec(_ context.Context, args ...string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	joined := strings.Join(args, " ")
	if f.down && !strings.HasPrefix(joined, "api -i") {
		return nil, "HTTP 502: Bad Gateway", errors.New("exit status 1")
	}
	switch {
	case strings.HasPrefix(joined, "issue list"):
		f.listCalls = append(f.listCalls, args)
		fields := args[slicesIndex(args, "--json")+1]
		if strings.Contains(fields, "body") || strings.Contains(fields, "comments") {
			return nil, "HTTP 502: Bad Gateway", errors.New("exit status 1")
		}
		var items []string
		for n := 1; n <= len(f.updated); n++ {
			items = append(items, fmt.Sprintf(`{"number":%d,"title":"Issue %d","url":"u/%d","updatedAt":%q,"labels":[{"name":"machine:box"}]}`, n, n, n, f.updated[n]))
		}
		return []byte("[" + strings.Join(items, ",") + "]"), "", nil
	case strings.HasPrefix(joined, "api repos/org/app/issues/") && !strings.Contains(joined, "comments"):
		var n int
		fmt.Sscanf(args[1], "repos/org/app/issues/%d", &n)
		f.viewed = append(f.viewed, n)
		return []byte(fmt.Sprintf(`{"body":"body %d","comments":1}`, n)), "", nil
	case strings.Contains(joined, "/comments"):
		var n int
		fmt.Sscanf(args[2], "repos/org/app/issues/%d/comments", &n)
		f.comments = append(f.comments, n)
		return []byte(fmt.Sprintf(`{"body":"comment %d","createdAt":"2026-12-01T10:00:00Z","author":{"login":"owner"}}`, n)), "", nil
	case strings.HasPrefix(joined, "pr list"):
		return []byte("[]"), "", nil
	case strings.HasPrefix(joined, "api graphql"):
		return []byte(`{"data":{"r0":{}}}`), "", nil
	}
	return nil, "no such call", errors.New("exit status 1")
}

func slicesIndex(args []string, want string) int {
	for n, a := range args {
		if a == want {
			return n
		}
	}
	return -1
}

// withFakeIssues replaces gh, the clocks of the retries, and every cache.
func withFakeIssues(t *testing.T, f *fakeIssues) *[]time.Duration {
	t.Helper()
	oldExec, oldDir, oldSleep, oldDelays := ghExec, condDir, sleep, retryDelays
	dir := t.TempDir()
	var slept []time.Duration
	ghExec, condDir = f.exec, func() string { return dir }
	sleep = func(_ context.Context, d time.Duration) { slept = append(slept, d) }
	reset()
	t.Cleanup(func() { ghExec, condDir, sleep, retryDelays = oldExec, oldDir, oldSleep, oldDelays; reset() })
	return &slept
}

func reset() {
	listCache, openPRCache, mergedPRCache = readCache[[]Issue]{}, readCache[map[int]PR]{}, readCache[map[int]bool]{}
	depsCache = readCache[map[int][]Dep]{ttl: depsTTL}
	lists.Lock()
	lists.by = map[string]*health{}
	lists.Unlock()
	commentCache.Lock()
	commentCache.kept = map[string]keptComments{}
	commentCache.Unlock()
}

var boxQueue = config.IssueSource{Repo: "org/app", Label: "machine:box"}

func TestAListThatGitHubCannotAnswerHeavyIsReadLightAndTheTextOfEachIssueSeparately(t *testing.T) {
	f := &fakeIssues{updated: map[int]string{1: "2026-12-01T10:00:00Z", 2: "2026-12-01T11:00:00Z"}}
	withFakeIssues(t, f)
	issues, err := GH{}.List(context.Background(), boxQueue)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 2 || issues[1].Body != "body 2" || len(issues[1].Comments) != 1 || issues[1].Comments[0].Body != "comment 2" || issues[1].Title != "Issue 2" || issues[1].Repo != "org/app" {
		t.Fatalf("issues = %+v, want the title from the list and the body and comment read for each", issues)
	}
	if issues[0].Stale != nil {
		t.Fatalf("a good read is marked stale: %+v", issues[0].Stale)
	}
}

func TestOnlyAnIssueThatChangedIsReadAgainForItsText(t *testing.T) {
	f := &fakeIssues{updated: map[int]string{1: "2026-12-01T10:00:00Z", 2: "2026-12-01T11:00:00Z"}}
	withFakeIssues(t, f)
	if _, err := (GH{}).List(context.Background(), boxQueue); err != nil {
		t.Fatal(err)
	}
	f.viewed, f.comments = nil, nil
	f.updated[2] = "2026-12-01T12:00:00Z"
	listCache = readCache[[]Issue]{} // the share of the first read is over
	issues, err := GH{}.List(context.Background(), boxQueue)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.viewed) != "[2]" || fmt.Sprint(f.comments) != "[2]" {
		t.Fatalf("read the body of %v and the comments of %v, want only #2, which changed", f.viewed, f.comments)
	}
	if issues[0].Body != "body 1" || issues[0].Comments[0].Body != "comment 1" {
		t.Fatalf("issue 1 = %+v, want its kept text", issues[0])
	}
}

func TestAListThatFailsIsReadAgainAfterBackoffThenTheLastGoodListIsUsed(t *testing.T) {
	f := &fakeIssues{updated: map[int]string{1: "2026-12-01T10:00:00Z"}}
	slept := withFakeIssues(t, f)
	if _, err := (GH{}).List(context.Background(), boxQueue); err != nil {
		t.Fatal(err)
	}
	f.down = true
	listCache = readCache[[]Issue]{}
	now = func() time.Time { return time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = time.Now })

	issues, err := GH{}.List(context.Background(), boxQueue)
	if err != nil {
		t.Fatalf("list = %v, want the last good list", err)
	}
	if fmt.Sprint(*slept) != "[2s 5s 10s]" {
		t.Fatalf("waited %v, want 2s, 5s, 10s", *slept)
	}
	if len(issues) != 1 || issues[0].Body != "body 1" || issues[0].Stale == nil || issues[0].Stale.Fails != 1 || !strings.Contains(issues[0].Stale.Err, "502") {
		t.Fatalf("issues = %+v, want the kept issue marked stale with the error", issues)
	}
}

func TestStatusAlertsOnlyAfterReadsFailInARowAndAlreadyFailingReadsAreNotHeldUp(t *testing.T) {
	f := &fakeIssues{updated: map[int]string{1: "2026-12-01T10:00:00Z"}}
	slept := withFakeIssues(t, f)
	if _, err := (GH{}).List(context.Background(), boxQueue); err != nil {
		t.Fatal(err)
	}
	f.down = true
	var last *Stale
	for fails := 1; fails <= StaleAlertAfter; fails++ {
		listCache = readCache[[]Issue]{}
		issues, err := GH{}.List(context.Background(), boxQueue)
		if err != nil {
			t.Fatal(err)
		}
		last = issues[0].Stale
		if last.Fails != fails || last.Alert() != (fails == StaleAlertAfter) {
			t.Fatalf("after %d failed reads: fails %d, alert %v", fails, last.Fails, last.Alert())
		}
	}
	if len(*slept) != len(retryDelays) {
		t.Fatalf("waited %v: only the first failed read backs off", *slept)
	}
	if words := last.Words(last.Since.Add(12 * time.Minute)); !strings.Contains(words, "org/app (label machine:box)") || !strings.Contains(words, "12m0s ago") || !strings.Contains(words, "502") {
		t.Fatalf("words = %q, want the source, the age and the error", words)
	}
}

func TestAnotherProcessReadsTheQueueFromTheKeptListWhenGitHubFails(t *testing.T) {
	f := &fakeIssues{updated: map[int]string{1: "2026-12-01T10:00:00Z"}}
	withFakeIssues(t, f)
	if _, err := (GH{}).List(context.Background(), boxQueue); err != nil {
		t.Fatal(err)
	}
	reset() // `shed bump` is a process of its own: nothing is in memory
	f.down = true
	found, ok, err := Find(context.Background(), GH{}, []config.IssueSource{boxQueue}, 1)
	if err != nil || !ok || found.Title != "Issue 1" || found.Body != "body 1" || found.Stale == nil {
		t.Fatalf("find = %+v, %v, %v; want #1 from the kept list, marked stale", found, ok, err)
	}
}

func TestAListThatWasNeverReadWellIsAnError(t *testing.T) {
	f := &fakeIssues{updated: map[int]string{1: "2026-12-01T10:00:00Z"}, down: true}
	withFakeIssues(t, f)
	if _, err := (GH{}).List(context.Background(), boxQueue); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v, want the 502", err)
	}
}
