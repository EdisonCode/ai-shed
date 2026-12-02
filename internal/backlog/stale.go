package backlog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/edisoncode/ai-shed/internal/config"
)

// A read of GitHub's issues can fail for a while: a long list times out, or
// GitHub answers 5xx. The queue is then read from the last good list, so an
// idle worker still gets work and `shed bump` still finds its issue. The
// list is kept in memory and in the state directory, because `shed status`
// and `shed bump` are processes of their own.

// StaleAlertAfter is how many reads in a row fail before `shed status`
// reports the list as stale. One that fails and is read again in the next
// check is not worth the owner's attention.
const StaleAlertAfter = 3

// Stale says that an issue list is the last good read, and why.
type Stale struct {
	// Source names the list: its repository and what selects its issues.
	Source string
	// Since is when the list was last read well.
	Since time.Time
	// Fails is how many reads in a row failed.
	Fails int
	// Err is the last error.
	Err string
}

// Alert reports whether enough reads failed for the owner to hear of it.
func (s Stale) Alert() bool { return s.Fails >= StaleAlertAfter }

// Words says what the owner needs to know about the stale list.
func (s Stale) Words(now time.Time) string {
	return fmt.Sprintf("the issues of %s cannot be read from GitHub: the last good list, read %s ago, is used (%d reads failed in a row; last error: %s)",
		s.Source, now.Sub(s.Since).Round(time.Minute), s.Fails, s.Err)
}

// retryDelays are the waits between the reads of one list that failed.
var retryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}

// sleep waits for d, or until ctx is done; a test replaces it.
var sleep = func(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// now is the clock of the kept lists; a test replaces it.
var now = time.Now

// snapshotRewrite is how long a list that did not change is kept on disk
// before it is written again, so that its age there stays near the truth.
const snapshotRewrite = 10 * time.Minute

type snapshot struct {
	SavedAt time.Time `json:"saved_at"`
	Issues  []Issue   `json:"issues"`
}

// health is what is known of one source's reads.
type health struct {
	fails     int
	lastGood  time.Time
	wroteAt   time.Time
	wrote     []byte
	good      []Issue
	seededOld bool
}

var lists = struct {
	sync.Mutex
	by map[string]*health
}{by: map[string]*health{}}

func healthOf(key string) *health {
	h := lists.by[key]
	if h == nil {
		h = &health{}
		lists.by[key] = h
	}
	return h
}

func snapshotFile(key string) string {
	dir := condDir()
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, "lists", hex.EncodeToString(sum[:16])+".json")
}

func readSnapshot(key string) (snapshot, bool) {
	file := snapshotFile(key)
	if file == "" {
		return snapshot{}, false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return snapshot{}, false
	}
	var s snapshot
	if json.Unmarshal(data, &s) != nil {
		return snapshot{}, false
	}
	return s, true
}

// seed gives the caches of unchanged issues the list an earlier process
// kept, once per source, so that a process of its own does not read every
// issue again.
func seed(key string) {
	lists.Lock()
	h := healthOf(key)
	done := h.seededOld
	h.seededOld = true
	lists.Unlock()
	if done {
		return
	}
	if s, ok := readSnapshot(key); ok {
		keepComments(s.Issues)
	}
}

// readWithRetry runs read; a failure is read again after each of
// retryDelays, unless the source already failed in a row: its reads would
// only hold the check up. When every read fails, the last good list is
// returned with Stale set on each issue. It has none to give when the
// source was never read well, and the error is returned.
func readWithRetry(ctx context.Context, src config.IssueSource, read func() ([]Issue, error)) ([]Issue, error) {
	key := sourceKey(src)
	seed(key)
	lists.Lock()
	delays := retryDelays
	if healthOf(key).fails > 0 {
		delays = nil
	}
	lists.Unlock()
	issues, err := read()
	for _, d := range delays {
		if err == nil || ctx.Err() != nil {
			break
		}
		sleep(ctx, d)
		issues, err = read()
	}
	if err == nil {
		keepGood(key, issues)
		return issues, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	return staleList(key, src, err)
}

func keepGood(key string, issues []Issue) {
	lists.Lock()
	defer lists.Unlock()
	h := healthOf(key)
	h.fails, h.lastGood, h.good = 0, now(), slices.Clone(issues)
	file := snapshotFile(key)
	if file == "" {
		return
	}
	content, err := json.Marshal(issues)
	if err != nil || (bytes.Equal(content, h.wrote) && h.lastGood.Sub(h.wroteAt) < snapshotRewrite) {
		return
	}
	data, err := json.Marshal(snapshot{SavedAt: h.lastGood, Issues: issues})
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(file), 0o755) == nil && os.WriteFile(file, data, 0o644) == nil {
		h.wroteAt, h.wrote = h.lastGood, content
	}
}

// staleList returns the last good list of a source whose read failed.
func staleList(key string, src config.IssueSource, readErr error) ([]Issue, error) {
	lists.Lock()
	defer lists.Unlock()
	h := healthOf(key)
	h.fails++
	issues, since := h.good, h.lastGood
	if issues == nil {
		if s, ok := readSnapshot(key); ok {
			issues, since = s.Issues, s.SavedAt
		}
	}
	if issues == nil {
		return nil, readErr
	}
	stale := &Stale{Source: describe(src), Since: since, Fails: h.fails, Err: readErr.Error()}
	out := slices.Clone(issues)
	for n := range out {
		out[n].Stale = stale
	}
	return out, nil
}

func describe(src config.IssueSource) string {
	switch {
	case src.Label != "":
		return src.Repo + " (label " + src.Label + ")"
	case src.Query != "":
		return src.Repo + " (search " + src.Query + ")"
	case src.Assignee != "":
		return src.Repo + " (assignee " + src.Assignee + ")"
	}
	return src.Repo
}
