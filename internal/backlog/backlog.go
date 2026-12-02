// Package backlog reads a machine's open GitHub issues and finds the ones
// that wait on the owner.
package backlog

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edisoncode/ai-shed/internal/config"
)

type Issue struct {
	Repo      string    `json:"repo"`
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	URL       string    `json:"url"`
	UpdatedAt time.Time `json:"updatedAt"`
	Comments  []Comment `json:"comments"`
	Labels    []Label   `json:"labels"`
	// OpenPRs holds the repo's open pull requests by number. It is nil when
	// the lister did not look them up.
	OpenPRs map[int]PR `json:"-"`
	// MergedPRs holds the numbers of the repo's recently merged pull
	// requests. It is nil when the lister did not look them up.
	MergedPRs map[int]bool `json:"-"`
	// PRsUnread says why the lister could not read the repo's open or
	// merged pull requests; those of OpenPRs and MergedPRs are then nil.
	PRsUnread string `json:"-"`
	// Stale is set when GitHub could not be read and the issue comes from
	// the last good list.
	Stale *Stale `json:"-"`
	// Verify is set by the reader when the issue's repository verifies a
	// handed-back pull request before the owner reviews it.
	Verify bool `json:"-"`
	// MergeHigh is set by the reader when the repository lets shed queue
	// the merge of a high-risk pass too (merge_high).
	MergeHigh bool `json:"-"`
	// CrewLow is set by the reader when a crew-mate's pass at low risk
	// stands in for the verification (crew_low).
	CrewLow bool `json:"-"`
	// Deps are the issues this one waits for, with their state: the ones
	// its text names and the ones GitHub's blocked-by relation names. Nil
	// when the lister did not look them up.
	Deps []Dep `json:"-"`
	// DepLabels holds the labels of each issue in Deps, by repo#number, so
	// that a hold can say whether any queue of the fleet covers its blocker.
	// A pull request, and a dependency the lister did not look up, has none.
	DepLabels map[string][]string `json:"-"`
}

// PR is the state of an open pull request.
type PR struct {
	// Problem says why the pull request cannot merge as it stands, for
	// example "conflicts with the base branch". Empty when nothing is wrong.
	Problem string
	// Draft is set while the pull request is a draft.
	Draft bool
	// Pending is set while a check of its head still runs.
	Pending bool
	// AutoMerge is set when the pull request merges by itself once its
	// checks pass, or waits in a merge queue.
	AutoMerge bool
	// NoCI is set when checks were reported on its head and every one was
	// skipped or canceled: its CI did not run on it, as when its last
	// commit came while it was a draft that CI skips.
	NoCI bool
	// Head is the pull request's head commit.
	Head string
	// ProblemAt is when the last of its failed checks finished; zero when
	// none failed or GitHub gave no time.
	ProblemAt time.Time
}

type Label struct {
	Name string `json:"name"`
}

// LabelNames returns the issue's labels as plain names.
func (i Issue) LabelNames() []string {
	names := make([]string, len(i.Labels))
	for n, l := range i.Labels {
		names[n] = l.Name
	}
	return names
}

type Comment struct {
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	Author    Author    `json:"author"`
}

// Author is who wrote a comment.
type Author struct {
	Login string `json:"login"`
}

// Lister returns the open issues of one source, comments oldest first.
type Lister interface {
	List(ctx context.Context, src config.IssueSource) ([]Issue, error)
}

// Find returns the open issue with this number from the first of the sources
// that has it.
func Find(ctx context.Context, lister Lister, sources []config.IssueSource, number int) (Issue, bool, error) {
	for _, src := range sources {
		issues, err := lister.List(ctx, src)
		if err != nil {
			return Issue{}, false, err
		}
		for _, i := range issues {
			if i.Number == number {
				return i, true, nil
			}
		}
	}
	return Issue{}, false, nil
}

// Viewer reads one issue by its number, whatever queue it is in. The bool
// says whether it is open; an issue that does not exist is not.
type Viewer interface {
	View(ctx context.Context, repo string, number int) (Issue, bool, error)
}

// FindNow is Find for an issue whose labels may have just changed: GitHub's
// issue lists can lag a label change, a read by number does not. When no
// source lists the issue, it is read by number in each repository of the
// sources and taken when its labels now put it in one. A source with a
// query or an assignee cannot be told from the labels, and takes nothing
// this way. When nothing selects it, an open issue that was read is
// returned with false, so the caller can say what its labels are.
func FindNow(ctx context.Context, lister Lister, viewer Viewer, sources []config.IssueSource, number int) (Issue, bool, error) {
	if i, found, err := Find(ctx, lister, sources, number); err != nil || found {
		return i, found, err
	}
	var seen Issue
	var repos []string
	for _, src := range sources {
		if !slices.Contains(repos, src.Repo) {
			repos = append(repos, src.Repo)
		}
	}
	for _, repo := range repos {
		i, open, err := viewer.View(ctx, repo, number)
		if err != nil {
			return Issue{}, false, err
		}
		if !open {
			continue
		}
		for _, src := range sources {
			if src.Repo == repo && src.Query == "" && src.Assignee == "" && slices.Contains(i.LabelNames(), src.Label) {
				return i, true, nil
			}
		}
		seen = i
	}
	return seen, false, nil
}

// GH lists issues with the GitHub CLI, so shed needs no token of its own.
type GH struct{}

func (GH) List(ctx context.Context, src config.IssueSource) ([]Issue, error) {
	issues, err := listCache.get(sourceKey(src), func() ([]Issue, error) {
		issues, err := readWithRetry(ctx, src, func() ([]Issue, error) { return openIssues(ctx, src) })
		if err != nil {
			return nil, err
		}
		open, openErr := openPRCache.get(src.Repo, func() (map[int]PR, error) { return openPRs(ctx, src.Repo) })
		merged, mergedErr := mergedPRCache.get(src.Repo, func() (map[int]bool, error) { return recentlyMerged(ctx, src.Repo) })
		withPRs(issues, open, openErr, merged, mergedErr)
		// A stale list is read while GitHub fails: its dependencies stay
		// unknown rather than hold up the queue.
		stale := len(issues) > 0 && issues[0].Stale != nil
		if err := cachedDeps(ctx, src.Repo, issues); err != nil && !stale {
			return nil, err
		}
		return issues, nil
	})
	return sharedList(issues), err
}

// GraphQLQuota is how much of the account's hourly GraphQL quota is left,
// and when it resets. Asking costs none of it.
func (GH) GraphQLQuota(ctx context.Context) (int, time.Time, error) {
	out, err := gh(ctx, "api", "rate_limit")
	if err != nil {
		return 0, time.Time{}, err
	}
	var limits struct {
		Resources struct {
			GraphQL struct {
				Remaining int   `json:"remaining"`
				Reset     int64 `json:"reset"`
			} `json:"graphql"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(out, &limits); err != nil {
		return 0, time.Time{}, fmt.Errorf("gh api rate_limit: parse output: %w", err)
	}
	return limits.Resources.GraphQL.Remaining, time.Unix(limits.Resources.GraphQL.Reset, 0), nil
}

// openIssues reads a source's open issues. A source that is only a label is
// read with conditional reads, which cost nothing while it does not change;
// a search, an assignee, or a list longer than a page is read in one query.
func openIssues(ctx context.Context, src config.IssueSource) ([]Issue, error) {
	if src.Label != "" && src.Query == "" && src.Assignee == "" {
		issues, err := restIssues(ctx, src)
		if err == nil {
			return issues, nil
		}
		// Read in one query; its comments let the next read be conditional.
		return issueList(ctx, src, "--state", "open")
	}
	return issueList(ctx, src, "--state", "open")
}

// recentlyMerged reads the repository's recently merged pull requests with
// conditional reads, or in one query when those fail.
func recentlyMerged(ctx context.Context, repo string) (map[int]bool, error) {
	if merged, err := restMerged(ctx, repo); err == nil {
		return merged, nil
	}
	return mergedPRs(ctx, repo)
}

// cachedDeps sets each issue's open dependencies, read again only when the
// issues or what they say they depend on changed, or after depsTTL.
func cachedDeps(ctx context.Context, repo string, issues []Issue) error {
	var key strings.Builder
	key.WriteString(repo)
	for _, i := range issues {
		fmt.Fprintf(&key, " %d:%v", i.Number, DependencyRefs(i))
	}
	deps, err := depsCache.get(key.String(), func() (map[int][]Dep, error) {
		read := slices.Clone(issues)
		if err := resolveDeps(ctx, repo, read); err != nil {
			return nil, err
		}
		byNumber := map[int][]Dep{}
		for _, i := range read {
			byNumber[i.Number] = i.Deps
		}
		return byNumber, nil
	})
	if err != nil {
		return err
	}
	for n := range issues {
		issues[n].Deps = deps[issues[n].Number]
		if issues[n].Deps == nil && len(issues) > 0 {
			issues[n].Deps = []Dep{}
		}
	}
	return nil
}

// sourceKey names a source for the cache of issue lists.
func sourceKey(src config.IssueSource) string {
	return src.Repo + "\x00" + src.Label + "\x00" + src.Query + "\x00" + src.Assignee
}

// PRsUnreadWords say what a failed read of a repository's pull requests
// does to its queue.
const PRsUnreadWords = "cannot read the pull requests, so rework and merged work are not seen until they can be; issues are still handed out"

// withPRs gives each issue the repository's pull requests. Pull requests
// that could not be read stay unknown, and the issues are still listed: a
// queue whose issues are not listed hands nothing to an idle worker, and
// an issue whose pull request waits on the owner waits on its signal, not
// on the listing.
func withPRs(issues []Issue, open map[int]PR, openErr error, merged map[int]bool, mergedErr error) {
	unread := errors.Join(openErr, mergedErr)
	for i := range issues {
		issues[i].OpenPRs, issues[i].MergedPRs = open, merged
		if unread != nil {
			issues[i].PRsUnread = strings.ReplaceAll(unread.Error(), "\n", "; ")
		}
	}
}

// View reads the issue by its number. One the repository does not have is
// not open.
func (GH) View(ctx context.Context, repo string, number int) (Issue, bool, error) {
	out, err := gh(ctx, "issue", "view", strconv.Itoa(number), "--repo", repo, "--json", "number,title,state,labels")
	if err != nil {
		if strings.Contains(err.Error(), "Could not resolve to an issue") {
			return Issue{}, false, nil
		}
		return Issue{}, false, err
	}
	return parseView(out, repo)
}

func parseView(data []byte, repo string) (Issue, bool, error) {
	var i struct {
		Issue
		State string `json:"state"`
	}
	if err := json.Unmarshal(data, &i); err != nil {
		return Issue{}, false, fmt.Errorf("gh issue view %s: parse output: %w", repo, err)
	}
	i.Issue.Repo = repo
	return i.Issue, i.State == "OPEN", nil
}

// mergedLimit is how many of the latest merged pull requests are asked for.
// A hand-back that names an older one is not taken as finished, and its
// issue is handed out as before.
const mergedLimit = 200

func mergedPRs(ctx context.Context, repo string) (map[int]bool, error) {
	out, stderr, err := ghExec(ctx, "pr", "list", "--repo", repo, "--state", "merged", "--limit", strconv.Itoa(mergedLimit), "--json", "number")
	if err != nil {
		return nil, fmt.Errorf("gh pr list %s --state merged: %w: %s", repo, err, stderr)
	}
	var prs []struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(out, &prs); err != nil {
		return nil, fmt.Errorf("gh pr list %s --state merged: parse output: %w", repo, err)
	}
	merged := make(map[int]bool, len(prs))
	for _, pr := range prs {
		merged[pr.Number] = true
	}
	return merged, nil
}

// Closed returns the source's issues that were closed after since. Their
// open pull requests are not looked up.
func (GH) Closed(ctx context.Context, src config.IssueSource, since time.Time) ([]Issue, error) {
	// The search is by day; the caller's window is narrowed by what it does
	// with each issue's pull request.
	return issueList(ctx, src, "--state", "closed", "--search", "closed:>="+since.UTC().Format("2006-01-02"))
}

// listFields are the fields one query for a list asks for. The body and
// the comments are what make a long list too heavy for GitHub to answer, so
// they are read for each issue that changed (readIssueText).
const listFields = "number,title,url,updatedAt,labels"

func issueList(ctx context.Context, src config.IssueSource, filter ...string) ([]Issue, error) {
	args := append([]string{"issue", "list", "--repo", src.Repo, "--limit", "200", "--json", listFields}, filter...)
	if src.Label != "" {
		args = append(args, "--label", src.Label)
	}
	if src.Assignee != "" {
		args = append(args, "--assignee", src.Assignee)
	}
	if src.Query != "" {
		args = withSearch(args, src.Query)
	}
	out, stderr, err := ghExec(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("gh issue list %s: %w: %s", src.Repo, err, stderr)
	}
	var issues []Issue
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, fmt.Errorf("gh issue list %s: parse output: %w", src.Repo, err)
	}
	for i := range issues {
		issues[i].Repo = src.Repo
	}
	if err := readIssueText(ctx, issues); err != nil {
		return nil, err
	}
	return issues, nil
}

// textReads is how many issues' bodies and comments are read at once.
const textReads = 8

// readIssueText gives each issue its body and comments. One that did not
// change since they were last read keeps them.
func readIssueText(ctx context.Context, issues []Issue) error {
	var changed []int
	for n, i := range issues {
		if body, comments, ok := keptIssueOf(i.Repo, i.Number, i.UpdatedAt); ok {
			issues[n].Body, issues[n].Comments = body, comments
		} else {
			changed = append(changed, n)
		}
	}
	errs := make([]error, len(issues))
	var wg sync.WaitGroup
	slots := make(chan struct{}, textReads)
	for _, n := range changed {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			issues[n].Body, issues[n].Comments, errs[n] = issueText(ctx, issues[n].Repo, issues[n].Number)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	keepComments(issues)
	return nil
}

// issueText reads an issue's body and every comment, oldest first. The
// signals are read from the last comments, so a page of the first ones is
// not enough.
func issueText(ctx context.Context, repo string, number int) (string, []Comment, error) {
	out, err := gh(ctx, "api", fmt.Sprintf("repos/%s/issues/%d", repo, number))
	if err != nil {
		return "", nil, err
	}
	var raw struct {
		Body     string `json:"body"`
		Comments int    `json:"comments"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return "", nil, fmt.Errorf("gh api %s#%d: parse output: %w", repo, number, err)
	}
	if raw.Comments == 0 {
		return raw.Body, nil, nil
	}
	comments, err := allComments(ctx, repo, number)
	return raw.Body, comments, err
}

// allComments reads every comment of the issue, oldest first.
func allComments(ctx context.Context, repo string, number int) ([]Comment, error) {
	out, stderr, err := ghExec(ctx, "api", "--paginate", fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", repo, number),
		"--jq", ".[] | {body, createdAt: .created_at, author: {login: .user.login}}")
	if err != nil {
		return nil, fmt.Errorf("gh api %s#%d comments: %w: %s", repo, number, err, stderr)
	}
	comments, err := parseComments(out)
	if err != nil {
		return nil, fmt.Errorf("gh api %s#%d comments: %w", repo, number, err)
	}
	return comments, nil
}

// parseComments reads comments given one JSON object per line.
func parseComments(out []byte) ([]Comment, error) {
	var comments []Comment
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var c Comment
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("parse comments: %w", err)
		}
		comments = append(comments, c)
	}
	return comments, nil
}

// withSearch adds a search to the arguments. gh takes one --search: a second
// would replace the first, so the terms are joined.
func withSearch(args []string, query string) []string {
	for i, a := range args {
		if a == "--search" && i+1 < len(args) {
			args[i+1] += " " + query
			return args
		}
	}
	return append(args, "--search", query)
}

// Claim puts the label on an issue, which puts it in the queue the label
// selects. shed changes nothing else on GitHub.
// Claim puts a queue label on an issue, and takes off the label of the pool
// it came from, if any.
func (GH) Claim(ctx context.Context, repo string, number int, add, remove string) error {
	args := []string{"issue", "edit", strconv.Itoa(number), "--repo", repo, "--add-label", add}
	if remove != "" {
		args = append(args, "--remove-label", remove)
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh issue edit %s#%d: %w: %s", repo, number, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Relabel puts a label on an issue and takes another off; either may be
// empty.
func (GH) Relabel(ctx context.Context, repo string, number int, add, remove string) error {
	args := []string{"issue", "edit", strconv.Itoa(number), "--repo", repo}
	if add != "" {
		args = append(args, "--add-label", add)
	}
	if remove != "" {
		args = append(args, "--remove-label", remove)
	}
	if add == "" && remove == "" {
		return nil
	}
	if _, err := gh(ctx, args...); err != nil {
		return fmt.Errorf("relabel %s#%d: %w", repo, number, err)
	}
	return nil
}

// Labeled lists the numbers of the repository's issues with the label: the
// open ones, or every one when closedToo is set.
func (GH) Labeled(ctx context.Context, repo, label string, closedToo bool) ([]int, error) {
	state := "open"
	if closedToo {
		state = "all"
	}
	out, err := gh(ctx, "issue", "list", "--repo", repo, "--label", label, "--state", state, "--limit", "1000", "--json", "number")
	if err != nil {
		return nil, err
	}
	var issues []struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, fmt.Errorf("gh issue list %s --label %s: parse output: %w", repo, label, err)
	}
	numbers := make([]int, len(issues))
	for n, i := range issues {
		numbers[n] = i.Number
	}
	return numbers, nil
}

// HasLabel reports whether the repository has the label, in any case.
func (GH) HasLabel(ctx context.Context, repo, label string) (bool, error) {
	out, err := gh(ctx, "label", "list", "--repo", repo, "--search", label, "--limit", "100", "--json", "name")
	if err != nil {
		return false, err
	}
	var labels []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out, &labels); err != nil {
		return false, fmt.Errorf("gh label list %s: parse output: %w", repo, err)
	}
	for _, l := range labels {
		if strings.EqualFold(l.Name, label) {
			return true, nil
		}
	}
	return false, nil
}

// RenameLabel renames a label of the repository. Every issue that has it,
// closed ones too, keeps it under the new name.
func (GH) RenameLabel(ctx context.Context, repo, from, to string) error {
	_, err := gh(ctx, "label", "edit", from, "--name", to, "--repo", repo)
	return err
}

// DeleteLabel deletes a label of the repository, from every issue.
func (GH) DeleteLabel(ctx context.Context, repo, label string) error {
	_, err := gh(ctx, "label", "delete", label, "--yes", "--repo", repo)
	return err
}

func openPRs(ctx context.Context, repo string) (map[int]PR, error) {
	cmd := exec.CommandContext(ctx, "gh", "pr", "list", "--repo", repo, "--state", "open", "--limit", "1000",
		"--json", "number,headRefOid,mergeable,isDraft,statusCheckRollup,autoMergeRequest")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gh pr list %s: %w: %s", repo, err, strings.TrimSpace(stderr.String()))
	}
	return parsePRs(out)
}

// check is one entry of a pull request's checks: a check run (Name and
// Conclusion) or a commit status (Context and State).
type check struct {
	Name       string `json:"name"`
	Context    string `json:"context"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
	// Status is a check run's progress: QUEUED, IN_PROGRESS, COMPLETED.
	Status string `json:"status"`
	// CompletedAt is when a check run finished.
	CompletedAt time.Time `json:"completedAt"`
}

func parsePRs(data []byte) (map[int]PR, error) {
	var prs []struct {
		Number    int       `json:"number"`
		Head      string    `json:"headRefOid"`
		Mergeable string    `json:"mergeable"`
		Draft     bool      `json:"isDraft"`
		Checks    []check   `json:"statusCheckRollup"`
		AutoMerge *struct{} `json:"autoMergeRequest"`
	}
	if err := json.Unmarshal(data, &prs); err != nil {
		return nil, fmt.Errorf("gh pr list: parse output: %w", err)
	}
	open := make(map[int]PR, len(prs))
	for _, pr := range prs {
		open[pr.Number] = PR{Problem: prProblem(pr.Mergeable, pr.Checks), Draft: pr.Draft, Pending: pending(pr.Checks), AutoMerge: pr.AutoMerge != nil, NoCI: noCI(pr.Checks), Head: pr.Head, ProblemAt: problemAt(pr.Checks)}
	}
	return open, nil
}

// pending reports whether a check still runs: a check run that has not
// completed, or a commit status that is pending.
func pending(checks []check) bool {
	for _, c := range checks {
		if (c.Name != "" && c.Status != "" && c.Status != "COMPLETED") || c.State == "PENDING" || c.State == "EXPECTED" {
			return true
		}
	}
	return false
}

// problemAt is when the last failed check finished.
func problemAt(checks []check) time.Time {
	var at time.Time
	for _, c := range checks {
		if failed[c.Conclusion] && c.CompletedAt.After(at) {
			at = c.CompletedAt
		}
	}
	return at
}

// noCI reports whether checks were reported and every one was skipped or
// canceled: nothing ran.
func noCI(checks []check) bool {
	for _, c := range checks {
		if c.Conclusion != "SKIPPED" && c.Conclusion != "CANCELLED" {
			return false
		}
	}
	return len(checks) > 0
}

// RestartCI starts the pull request's CI on its head again: it is made a
// draft and ready again, which fires the ready_for_review event that CI
// built to skip drafts runs on.
func (GH) RestartCI(ctx context.Context, repo string, pr int) error {
	for _, args := range [][]string{{"--undo"}, nil} {
		cmd := exec.CommandContext(ctx, "gh", append([]string{"pr", "ready", strconv.Itoa(pr), "--repo", repo}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("gh pr ready %s#%d %s: %w: %s", repo, pr, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
	}
	return nil
}

// MarkReady marks a draft pull request ready for review, which starts its
// CI, and says so on its issue.
func (GH) MarkReady(ctx context.Context, repo string, issue, pr int, comment string) error {
	for _, args := range [][]string{
		{"pr", "ready", strconv.Itoa(pr), "--repo", repo},
		{"issue", "comment", strconv.Itoa(issue), "--repo", repo, "--body", comment},
	} {
		cmd := exec.CommandContext(ctx, "gh", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("gh %s %s %s#%s: %w: %s", args[0], args[1], repo, args[2], err, strings.TrimSpace(stderr.String()))
		}
	}
	return nil
}

var failed = map[string]bool{"FAILURE": true, "TIMED_OUT": true, "STARTUP_FAILURE": true, "ERROR": true}

// prProblem says what stops a pull request from merging: a conflict first,
// since a rebase reruns the checks anyway.
// stillDraft follows the pull request in the rework of one that is still a
// draft.
const stillDraft = "is still a draft"

// failedCheckProblem starts the problem of a pull request a check failed on.
const failedCheckProblem = "has a failed check"

func prProblem(mergeable string, checks []check) string {
	if mergeable == "CONFLICTING" {
		return "conflicts with the base branch"
	}
	for _, c := range checks {
		if failed[c.Conclusion] || failed[c.State] {
			return fmt.Sprintf("%s (%s)", failedCheckProblem, cmp.Or(c.Name, c.Context))
		}
	}
	return ""
}

// Waiting returns the names of the signals that are open on the issue: the
// reasons it waits on the owner. While the issue needs a worker again (see
// Rework), what the worker asked the owner to look at or review is not among
// them: the work will change, and the worker asks again when it hands back.
// A question it asked the owner still is.
func Waiting(issue Issue, signals []config.Signal) []string {
	var open []string
	for _, a := range Asks(issue, signals) {
		open = append(open, a.Name)
	}
	return open
}

// Ask is one thing an issue asks of the owner: an open signal.
type Ask struct {
	// Name is the signal's name.
	Name string `json:"name"`
	// Since is when the worker last asked; zero when the comment has no time.
	Since time.Time `json:"since"`
	// PR is the pull request a follows_pr signal waits on; 0 for none.
	PR int `json:"pr,omitempty"`
	// NoPR is set when a follows_pr signal is open and its ask named no pull
	// request. No merge can close such an ask.
	NoPR bool `json:"no_pr,omitempty"`
	// WaitsFor is set when the pull request is a draft on purpose: the
	// hand-back says what it waits for, as in "#41 (draft: waits for #40)".
	// Such a pull request is not ready for the owner to review.
	WaitsFor string `json:"waits_for,omitempty"`
	// Effect is what answering the ask does: returns, in grace, read or
	// merge. Empty when it was not worked out.
	Effect string `json:"effect,omitempty"`
	// Left is what a hand-back that left no worker step says the owner has
	// to do, after OwnerActPhrase; empty when it says nothing.
	Left string `json:"left,omitempty"`
	// Text is what the worker wrote under the ask: the question and its
	// recommendation, or what to look at. Empty for one that follows a pull
	// request.
	Text string `json:"text,omitempty"`
	// Answer says what clears the ask, in the words of the fleet file's
	// signals: the comment that answers it, or the act that ends it.
	Answer string `json:"answer,omitempty"`
	// Phrases names the phrases a comment must start a line with to answer
	// the ask, quoted, as in "\"Owner ruling\""; empty for one that only an
	// act ends. It is a string so that an Ask stays comparable.
	Phrases string `json:"phrases,omitempty"`
	// Unheeded is when a comment written after the ask answered it in other
	// words: it has none of the phrases, so it changed nothing. Zero when
	// there is none.
	Unheeded time.Time `json:"unheeded,omitzero"`
	// Recommended is the answer a worker recommended for the ask, after
	// RecommendPhrase: the comment the owner can post to take it. Empty
	// when none was recommended since the ask.
	Recommended string `json:"recommended,omitempty"`
}

// RecommendPhrase begins the line on which a worker recommends the answer
// to an ask that waits on the owner. The answer follows it on the same
// line, so its own phrase does not begin a line and answers nothing.
const RecommendPhrase = "Shed recommends:"

// What names the ask and the pull request it waits on, as in "review #41".
func (a Ask) What() string {
	switch {
	case a.WaitsFor != "":
		return fmt.Sprintf("draft #%d (%s)", a.PR, a.WaitsFor)
	case a.PR != 0:
		return fmt.Sprintf("%s #%d", a.Name, a.PR)
	case a.NoPR:
		return a.Name + " (no pull request named)"
	case a.Left != "":
		return a.Name + ": " + a.Left
	}
	return a.Name
}

// Asks returns what the issue asks of the owner, in the order of the signals.
// Waiting says which asks are left out while the issue needs a worker again.
func Asks(issue Issue, signals []config.Signal) []Ask {
	rework := Rework(issue, signals) != ""
	verifying := unverified(issue, signals)
	if _, pr := lastHandBack(issue, signals); issue.OpenPRs[pr].AutoMerge || boarded(issue, signals) {
		// On its way to the merge: nothing about it waits on the owner.
		verifying = true
	}
	var asks []Ask
	for _, s := range signals {
		isOpen, pr, since, line := signalState(issue, s)
		if !isOpen || (rework && !s.SendsBack) || (verifying && s.FollowsPR) {
			// A review waits until a verifier has passed the work.
			continue
		}
		ask := Ask{Name: s.Name, Since: since}
		if s.FollowsPR {
			if issue.OpenPRs[pr].Draft {
				if !heldDraft(line) {
					// Unfinished work: Rework sends it to a worker.
					continue
				}
				ask.WaitsFor = draftNote(line)
			}
			ask.PR, ask.NoPR = pr, pr == 0
		} else {
			ask.Text = askSection(issue, s)
		}
		ask.Answer, ask.Phrases = answerWords(issue, s, ask, signals)
		if ask.Phrases != "" {
			ask.Unheeded = unheeded(issue, s, signals)
			ask.Recommended = recommended(issue, s)
		}
		asks = append(asks, ask)
	}
	if len(asks) == 0 && !rework {
		if since, left, ok := rested(issue, signals); ok {
			asks = append(asks, Ask{Name: NoStepAsk, Since: since, Left: left,
				Answer: "do that step, then close the issue, or write on it what a worker should do next"})
		}
	}
	return asks
}

// answerWords says what clears an ask and which phrases answer it, from the
// signal's own phrases.
func answerWords(issue Issue, s config.Signal, a Ask, signals []config.Signal) (string, string) {
	switch {
	case s.FollowsPR && a.PR != 0 && a.WaitsFor == "":
		return fmt.Sprintf("merge or close pull request #%d", a.PR), ""
	case s.FollowsPR || s.AnsweredBy == "":
		return "", ""
	case s.Name == config.EyesSignal && s.UnblockedBy != "":
		if state, _, _, _ := EyeCheck(issue, signals); state == EyesBlocked {
			return fmt.Sprintf("when the cause is gone, comment %q; or look yourself and comment %q", s.UnblockedBy, s.AnsweredBy),
				fmt.Sprintf("%q or %q", s.UnblockedBy, s.AnsweredBy)
		}
	case len(s.Accept) > 0:
		return fmt.Sprintf("answer in a comment that starts %q (%q takes the work as it stands)", s.AnsweredBy, s.AnsweredBy+": "+s.Accept[0]),
			fmt.Sprintf("%q", s.AnsweredBy)
	}
	return fmt.Sprintf("answer in a comment that starts %q", s.AnsweredBy), fmt.Sprintf("%q", s.AnsweredBy)
}

// unheeded is when the latest comment after the signal's last ask was
// written that is not a hand-back, not one of shed's own, and has none of
// the signals' phrases: an answer in other words, which changes nothing.
// Zero when there is none.
func unheeded(issue Issue, s config.Signal, signals []config.Signal) time.Time {
	last := -1
	for i, c := range issue.Comments {
		if _, found := asked(strings.ToLower(c.Body), s); found {
			last = i
		}
	}
	var at time.Time
	if last < 0 {
		return at
	}
	for _, c := range issue.Comments[last+1:] {
		if settled(c.Body, signals) || mentionsSignal(strings.ToLower(c.Body), signals) || strings.HasPrefix(strings.TrimSpace(c.Body), ContractChangedPhrase) {
			continue
		}
		at = c.CreatedAt
	}
	return at
}

// recommended returns the answer recommended since the signal's last ask:
// the rest of the line after RecommendPhrase in the latest comment that
// has it. Empty for none.
func recommended(issue Issue, s config.Signal) string {
	last := -1
	for i, c := range issue.Comments {
		if _, found := asked(strings.ToLower(c.Body), s); found {
			last = i
		}
	}
	answer := ""
	if last < 0 {
		return answer
	}
	for _, c := range issue.Comments[last+1:] {
		if askAt(strings.ToLower(c.Body), strings.ToLower(RecommendPhrase)) >= 0 {
			answer, _ = noteAfter(c.Body, RecommendPhrase)
		}
	}
	return answer
}

// mentionsSignal reports whether a comment uses any phrase of the signals:
// one that does was written for shed, if not to this ask. body is lower
// case.
func mentionsSignal(body string, signals []config.Signal) bool {
	for _, s := range signals {
		for _, phrase := range []string{s.Ask, s.AnsweredBy, s.FailedBy, s.BlockedBy, s.UnblockedBy, s.HandBack} {
			if phrase != "" && strings.Contains(body, strings.ToLower(phrase)) {
				return true
			}
		}
	}
	return false
}

// Rework says why an issue that was handed back needs a worker again. Its
// open pull request needs a change (the owner answered with more than an
// acceptance, it cannot merge, or shed took it off a merge train), or the
// eye check of its merged work failed and the hand-back asks the owner
// nothing. Empty when it does not.
func Rework(issue Issue, signals []config.Signal) string {
	handBack, pr := lastHandBack(issue, signals)
	open, isOpen := issue.OpenPRs[pr]
	var reasons []string
	if failedLook(issue, signals) {
		reasons = append(reasons, "the eye check failed: fix what it found (see the Eyes failed hand-back), then hand back again")
	}
	if change := ContractPending(issue, signals); change != "" && handBack >= 0 {
		reasons = append(reasons, fmt.Sprintf("a contract this slice uses changed (%s): check your part against the goal brief, change it if it must, and hand back with %q in the hand-back", strings.TrimSpace(strings.TrimPrefix(change, ContractChangedPhrase)), ContractCheckedPhrase))
	}
	if missing := NoDataLook(issue, signals); missing != "" {
		reasons = append(reasons, fmt.Sprintf("the eye check was blocked because staging lacks the state it needs (%s): add a seed that makes it, in the repository's tool for staging states, then hand back again with the eye check and how to run the seed", missing))
	}
	if handBack < 0 || !isOpen {
		return strings.Join(reasons, "; ")
	}
	for _, s := range signals {
		if !s.SendsBack || s.AnsweredBy == "" {
			continue
		}
		// The last answer rules: an acceptance after a change was asked for
		// takes the change back.
		if last := lastComment(issue, s.AnsweredBy); last > handBack && !accepts(issue.Comments[last].Body, s) {
			reasons = append(reasons, fmt.Sprintf("the owner answered in the issue (%s) after pull request #%d was handed back; read the answer and apply it; if it asks for no change, hand back again and say so", s.AnsweredBy, pr))
			break
		}
	}
	if open.Problem != "" && !answered(issue, handBack, open) {
		reasons = append(reasons, fmt.Sprintf("pull request #%d %s", pr, open.Problem))
	}
	if off, _, reverify := offTrain(issue, handBack, pr); off >= 0 && !reverify {
		why, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(issue.Comments[off].Body), OffTrainPhrase), ReworkPhrase)
		why = strings.TrimSuffix(strings.TrimSpace(why), ".")
		reasons = append(reasons, fmt.Sprintf("shed took it off the merge train: %s; fix what it found and hand back again", why))
	}
	if open.Draft {
		for _, s := range signals {
			if isOpen, _, _, line := signalState(issue, s); s.FollowsPR && isOpen && !heldDraft(line) {
				reasons = append(reasons, fmt.Sprintf("pull request #%d "+stillDraft+": finish it (rebase on the base branch, run the gate, mark it ready with auto-merge), or hand back with what it waits for", pr))
				break
			}
		}
	}
	if c := CrewReview(issue, signals); c.State == CrewChanges {
		reasons = append(reasons, fmt.Sprintf("a crew-mate's review of pull request #%d asked for changes: %s (see the Crew review comment); make them, or answer the crew-mate and hand back saying why not", pr, c.Note))
	}
	if v := Verification(issue, signals); v.State == VerifyFailed {
		reasons = append(reasons, fmt.Sprintf("the verifier sent pull request #%d back: %s; fix what it found and hand back again", pr, v.Note))
	}
	return strings.Join(reasons, "; ")
}

// answered reports whether the pull request's failed check finished before
// the hand-back at index: the worker handed back with the failure in front
// of it, so sending it back again changes nothing. It waits for the check
// to run again, or for the owner.
func answered(issue Issue, index int, open PR) bool {
	return open.Problem != "conflicts with the base branch" && !open.ProblemAt.IsZero() && issue.Comments[index].CreatedAt.After(open.ProblemAt)
}

// HandedBackRed says why the issue's handed-back pull request waits for a
// check to run again: its failed check finished before the hand-back. ""
// when it does not.
func HandedBackRed(issue Issue, signals []config.Signal) string {
	index, pr := lastHandBack(issue, signals)
	open, isOpen := issue.OpenPRs[pr]
	if index < 0 || !isOpen || open.Problem == "" || !answered(issue, index, open) {
		return ""
	}
	return fmt.Sprintf("pull request #%d %s before its last hand-back: it waits for the check to run again, which its supervisor starts", pr, open.Problem)
}

// Ruled reports whether the owner answered a question of the issue's last
// hand-back and no worker has handed back since: the answer waits for a
// worker. Such an issue goes ahead of new work.
func Ruled(issue Issue, signals []config.Signal) bool {
	for _, s := range signals {
		if !s.SendsBack || s.AnsweredBy == "" {
			continue
		}
		question, last := -1, -1
		for i, c := range issue.Comments {
			body := strings.ToLower(c.Body)
			if s.HandBack == "" || strings.Contains(body, strings.ToLower(s.HandBack)) {
				last = i
			}
			if value, found := asked(body, s); found && !isClear(value, s.Clear) {
				question = i
			}
		}
		if answer := lastComment(issue, s.AnsweredBy); question >= 0 && answer > question && answer > last {
			return true
		}
	}
	return false
}

// Decided returns the choices a worker made by itself and recorded in the
// issue's last hand-back, one per entry; nil for none.
func Decided(issue Issue, signals []config.Signal) []string {
	for _, s := range signals {
		if s.Decided == "" {
			continue
		}
		for i := len(issue.Comments) - 1; i >= 0; i-- {
			body := issue.Comments[i].Body
			if s.HandBack != "" && !strings.Contains(strings.ToLower(body), strings.ToLower(s.HandBack)) {
				continue
			}
			return decidedIn(body, s)
		}
	}
	return nil
}

// decidedIn reads the entries after the signal's Decided phrase: the rest of
// its line, then the lines of the list that follows, up to an empty line or
// the next of the hand-back's own headings ("**PR:**").
func decidedIn(body string, s config.Signal) []string {
	return entriesAfter(body, s.Decided, s.Clear)
}

// entriesAfter reads the entries after a phrase: the rest of its line, then
// the lines of the list that follows, up to an empty line or the next of the
// hand-back's own headings. A first entry that is a clear word is none.
func entriesAfter(body, phrase string, clear []string) []string {
	at := strings.Index(strings.ToLower(body), strings.ToLower(phrase))
	if phrase == "" || at < 0 {
		return nil
	}
	var entries []string
	for n, line := range strings.Split(body[at+len(phrase):], "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "*_"))
		switch {
		case line == "" && n == 0:
			continue
		case line == "" || strings.HasPrefix(line, "#") || headingRE.MatchString(line):
			return entries
		case n == 0 && isClear(strings.ToLower(line), clear):
			return nil
		}
		entries = append(entries, strings.TrimSpace(entryRE.ReplaceAllString(line, "")))
	}
	return entries
}

var (
	// headingRE matches a line that opens another part of a hand-back, such
	// as "PR:** #41" once the leading emphasis is cut.
	headingRE = regexp.MustCompile(`^[A-Z][A-Za-z ]{1,30}:\*\*`)
	entryRE   = regexp.MustCompile(`^([-*]|\d+[.)])\s+`)
)

// accepts reports whether an answer takes the work as it stands: the text
// after the answering phrase starts with one of the signal's accept words.
func accepts(body string, s config.Signal) bool {
	value, _ := afterPhrase(strings.ToLower(body), strings.ToLower(s.AnsweredBy))
	return isClear(strings.TrimLeft(value, ": \t\r\n*_`\"'"), s.Accept)
}

// lastHandBack returns the position of the last comment in which a worker
// handed back a pull request, and that pull request's number; -1 for none.
func lastHandBack(issue Issue, signals []config.Signal) (index, pr int) {
	index, pr, _ = handBack(issue, signals)
	return index, pr
}

// Remaining returns what the issue's last hand-back says is still to do,
// one per entry; nil when it says nothing, or none.
func Remaining(issue Issue, signals []config.Signal) []string {
	for _, s := range signals {
		if !s.FollowsPR || s.Remaining == "" {
			continue
		}
		for i := len(issue.Comments) - 1; i >= 0; i-- {
			body := issue.Comments[i].Body
			if s.HandBack != "" && !strings.Contains(strings.ToLower(body), strings.ToLower(s.HandBack)) {
				continue
			}
			return entriesAfter(body, s.Remaining, []string{"none", "nothing"})
		}
	}
	return nil
}

// Finished returns the pull request that finished the issue, or 0. An
// issue is finished when the pull request its last hand-back follows has
// merged, the hand-back lists nothing still to do, and nobody has written
// on the issue since but in another hand-back. Such an issue may stay open,
// as when the merge was to a branch that does not close issues; handed out
// again, a worker finds nothing to do.
func Finished(issue Issue, signals []config.Signal) int {
	if issue.OpenPRs == nil || issue.MergedPRs == nil {
		return 0
	}
	index, pr := lastHandBack(issue, signals)
	if index < 0 || pr == 0 || !issue.MergedPRs[pr] || len(Remaining(issue, signals)) > 0 || failedLook(issue, signals) || NoDataLook(issue, signals) != "" {
		return 0
	}
	if _, open := issue.OpenPRs[pr]; open {
		return 0
	}
	for _, c := range issue.Comments[index+1:] {
		if !settled(c.Body, signals) {
			return 0
		}
	}
	return pr
}

// shedPhrases begin the comments shed writes itself on an issue. None of
// them asks a worker for anything.
var shedPhrases = []string{QueuedPhrase, BatchPhrase, ReleasedPhrase, "Unparked:", RecommendPhrase}

// settled reports whether a comment after a hand-back leaves the work as it
// was: another hand-back, a verifier's pass, a passed look, or one of shed's
// own comments. Anything else, such as the owner asking for more, may be
// work for a worker.
func settled(body string, signals []config.Signal) bool {
	if isHandBack(body, signals) || strings.Contains(body, "<!-- shed-cost ") {
		return true
	}
	if m := verdictRE.FindStringSubmatch(body); m != nil && strings.EqualFold(m[1], VerifiedPhrase) {
		return true
	}
	trimmed := strings.TrimLeft(body, " \t\r\n*_#>")
	for _, phrase := range shedPhrases {
		if strings.HasPrefix(trimmed, phrase) {
			return true
		}
	}
	for _, s := range signals {
		if s.Name == config.EyesSignal && answeredIn(strings.ToLower(body), s) {
			return true
		}
	}
	return false
}

// failedLook reports whether the last hand-back of the issue reports a failed
// eye check and leaves no decision open. The worker that failed the look
// decided the fix by the owner's defaults, so a worker takes the issue back;
// a decision still open (the risky case) waits on the owner as before. A
// later hand-back means a worker already answered the failure.
func failedLook(issue Issue, signals []config.Signal) bool {
	failedAt := -1
	for _, s := range signals {
		if s.Name != config.EyesSignal {
			continue
		}
		for i, c := range issue.Comments {
			if failedIn(strings.ToLower(c.Body), s) && isHandBack(c.Body, signals) {
				failedAt = i
			}
		}
	}
	if failedAt < 0 {
		return false
	}
	for _, c := range issue.Comments[failedAt+1:] {
		if isHandBack(c.Body, signals) {
			return false
		}
	}
	if state, _, _, _ := EyeCheck(issue, signals); state != EyesFailed {
		return false
	}
	for _, s := range signals {
		if s.Name == config.DecisionSignal {
			if open, _, _, _ := signalState(issue, s); open {
				return false
			}
		}
	}
	return true
}

// isHandBack reports whether a comment is a worker's hand-back. With no
// hand-back phrase, no comment can be told apart as one.
func isHandBack(body string, signals []config.Signal) bool {
	for _, s := range signals {
		if s.HandBack != "" && strings.Contains(strings.ToLower(body), strings.ToLower(s.HandBack)) {
			return true
		}
	}
	return false
}

// HandedPR returns the pull request the issue's latest hand-back named, or
// 0 when the hand-back names none.
func HandedPR(issue Issue, signals []config.Signal) int {
	_, pr := lastHandBack(issue, signals)
	return pr
}

// handBack is lastHandBack that also returns the first pull request the
// hand-back named, which may have merged while a later one is still open.
func handBack(issue Issue, signals []config.Signal) (index, pr, first int) {
	index = -1
	for _, s := range signals {
		if !s.FollowsPR {
			continue
		}
		for i, c := range issue.Comments {
			if value, found := asked(strings.ToLower(c.Body), s); found && i >= index {
				if n := openPR(issue, value); n != 0 {
					index, pr, first = i, n, prNumbers(value)[0]
				}
			}
		}
	}
	return index, pr, first
}

// lastComment returns the position of the last comment in which the phrase
// begins a line; -1 for none.
func lastComment(issue Issue, phrase string) int {
	last := -1
	for i, c := range issue.Comments {
		if askAt(strings.ToLower(c.Body), strings.ToLower(phrase)) >= 0 {
			last = i
		}
	}
	return last
}

// signalState reports whether the signal is open on the issue, the pull
// request its last ask named (0 for none), when that ask was made, and the
// line that named the pull request, as the worker wrote it. An ask may name
// several pull requests: the one that counts is the first that is still open.
func signalState(issue Issue, s config.Signal) (open bool, pr int, since time.Time, line string) {
	for _, c := range issue.Comments {
		body := strings.ToLower(c.Body)
		// The answer is tested first: a comment that both cites an earlier
		// answer and asks again leaves the signal open.
		if answeredIn(body, s) {
			open = false
		}
		if value, found := asked(body, s); found {
			open, pr, since = !isClear(value, s.Clear), openPR(issue, value), c.CreatedAt
			line = askLine(c.Body, s.Ask)
		}
		// A check that was done and failed is not asked for any more. It is
		// tested last: the comment that reports it may repeat the ask.
		if failedIn(body, s) {
			open = false
		}
	}
	// A signal that follows a pull request is over once that pull request is
	// merged or closed.
	if open && s.FollowsPR && pr != 0 && issue.OpenPRs != nil {
		if _, stillOpen := issue.OpenPRs[pr]; !stillOpen {
			return false, pr, since, line
		}
	}
	return open, pr, since, line
}

// askTextLimit bounds the text of an ask a page shows.
const askTextLimit = 1500

// askSection returns what the last comment that asks the signal wrote under
// its phrase, up to the next bold label or heading.
func askSection(issue Issue, s config.Signal) string {
	body := ""
	for _, c := range issue.Comments {
		if _, found := asked(strings.ToLower(c.Body), s); found {
			body = c.Body
		}
	}
	at := strings.Index(strings.ToLower(body), strings.ToLower(s.Ask))
	if at < 0 {
		return ""
	}
	text := strings.TrimLeft(body[at+len(s.Ask):], "*_ \t")
	for _, stop := range []string{"\n**", "\n#"} {
		if end := strings.Index(text, stop); end >= 0 {
			text = text[:end]
		}
	}
	text = strings.TrimSpace(text)
	if len(text) > askTextLimit {
		text = text[:askTextLimit] + "…"
	}
	return text
}

var draftRE = regexp.MustCompile(`(?i)\(draft\b[\s:,;-]*([^)]*)\)`)

// draftNote returns what a hand-back says its draft pull request waits for:
// the words after "draft" in the brackets that follow the number. "" when it
// says nothing.
func draftNote(line string) string {
	if m := draftRE.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// heldDraft reports whether a hand-back's draft says what it waits for, or
// carries shed's own park marker, which shed lifts itself. Any other draft is
// unfinished work.
func heldDraft(line string) bool {
	note := strings.ToLower(draftNote(line))
	return strings.Contains(note, "waits for") || strings.Contains(note, "wait for") || strings.EqualFold(note, ParkedNote)
}

var prRE = regexp.MustCompile(`#(\d+)`)

// prNumbers returns the pull requests named on the first line of the text.
func prNumbers(value string) []int {
	line, _, _ := strings.Cut(value, "\n")
	var numbers []int
	for _, m := range prRE.FindAllStringSubmatch(line, -1) {
		if n, _ := strconv.Atoi(m[1]); n != 0 {
			numbers = append(numbers, n)
		}
	}
	return numbers
}

// openPR returns the pull request that the first line of the text hands
// back: the first it names that is still open, or the first it names when
// none is, or 0. A hand-back may name the part that merged and the part
// that is still to be reviewed on one line.
func openPR(issue Issue, value string) int {
	numbers := prNumbers(value)
	for _, n := range numbers {
		if _, open := issue.OpenPRs[n]; open {
			return n
		}
	}
	if len(numbers) == 0 {
		return 0
	}
	return numbers[0]
}

// asked returns what follows the signal's ask in a comment. The ask counts
// only in a hand-back comment: the same words in a plan, a brief or a
// discussion ask the owner nothing. It counts only where it begins a line:
// "the others were not ready: #12" in a sentence asks nothing. body is lower
// case.
func asked(body string, s config.Signal) (string, bool) {
	if s.HandBack != "" && !strings.Contains(body, strings.ToLower(s.HandBack)) {
		return "", false
	}
	phrase := strings.ToLower(s.Ask)
	at := askAt(body, phrase)
	if at < 0 {
		return "", false
	}
	return strings.TrimLeft(body[at+len(phrase):], " \t\r\n*_`\"'"), true
}

// askAt returns where the phrase first begins a line of the body, after
// nothing but space and markdown (a list mark, a quote, emphasis); -1 for
// nowhere. body and phrase are lower case.
func askAt(body, phrase string) int {
	if phrase == "" {
		return -1
	}
	for from := 0; ; {
		i := strings.Index(body[from:], phrase)
		if i < 0 {
			return -1
		}
		at := from + i
		lineStart := strings.LastIndexByte(body[:at], '\n') + 1
		if strings.Trim(body[lineStart:at], " \t*_`>#-+.)0123456789") == "" {
			return at
		}
		from = at + 1
	}
}

// afterPhrase returns the text that follows the phrase where it first begins
// a line, without leading whitespace and markdown emphasis. body and phrase
// are lower case.
func afterPhrase(body, phrase string) (string, bool) {
	at := askAt(body, phrase)
	if at < 0 {
		return "", false
	}
	return strings.TrimLeft(body[at+len(phrase):], " \t\r\n*_`\"'"), true
}

func isClear(value string, clear []string) bool {
	for _, word := range clear {
		if strings.HasPrefix(value, strings.ToLower(word)) {
			return true
		}
	}
	return false
}

// answeredIn reports whether the comment gives the signal's answer. Like an
// ask, an answer counts only where it begins a line: a comment that tells a
// worker to "post Eyes checked or Eyes failed" answers nothing. body is
// lower case.
func answeredIn(body string, s config.Signal) bool {
	return s.AnsweredBy != "" && askAt(body, strings.ToLower(s.AnsweredBy)) >= 0
}

// failedIn reports whether the comment reports the check failed, where the
// phrase begins a line. body is lower case.
func failedIn(body string, s config.Signal) bool {
	return s.FailedBy != "" && askAt(body, strings.ToLower(s.FailedBy)) >= 0
}

// What an issue says about the eye check of its last handed-back pull request.
const (
	EyesAsked   = "asked"   // a worker asked for a look and nobody has looked
	EyesFailed  = "failed"  // someone looked and the work did not pass
	EyesPassed  = "passed"  // someone looked and said so
	EyesBlocked = "blocked" // a worker tried to look and could not
)

// EyeCheck reports whether the issue's handed-back work still owes a look
// (EyesAsked), was looked at and failed (EyesFailed) or passed (EyesPassed),
// could not be looked at (EyesBlocked), or never asked for one (""). pr is
// the pull request of the last hand-back, since is when the state began, and
// note is what stopped a blocked look.
func EyeCheck(issue Issue, signals []config.Signal) (state string, pr int, since time.Time, note string) {
	// The look is of work that merged: the first pull request the hand-back
	// named, whatever else it has open.
	_, _, pr = handBack(issue, signals)
	if pr == 0 {
		return "", 0, time.Time{}, ""
	}
	for _, s := range signals {
		if s.Name != config.EyesSignal {
			continue
		}
		for _, c := range issue.Comments {
			body := strings.ToLower(c.Body)
			// An answer with no ask before it answers nothing.
			if state != "" && answeredIn(body, s) {
				state, since = EyesPassed, c.CreatedAt
			}
			if value, found := asked(body, s); found {
				state, since = "", c.CreatedAt
				if !isClear(value, s.Clear) {
					state = EyesAsked
				}
			}
			if failedIn(body, s) {
				state, since = EyesFailed, c.CreatedAt
			}
			// A look that was done, or never asked for, cannot be blocked.
			if why, found := noteAfter(c.Body, s.BlockedBy); found && (state == EyesAsked || state == EyesBlocked) {
				state, since, note = EyesBlocked, c.CreatedAt, why
			}
			// The owner cleared what was in the way: the look is owed again.
			if state == EyesBlocked && s.UnblockedBy != "" && strings.Contains(body, strings.ToLower(s.UnblockedBy)) {
				state, since = EyesAsked, c.CreatedAt
			}
		}
	}
	if state != EyesBlocked {
		note = ""
	}
	return state, pr, since, note
}

// askLine returns the line that follows the ask where it begins a line, in
// the comment's own case.
func askLine(body, ask string) string {
	at := askAt(strings.ToLower(body), strings.ToLower(ask))
	if at < 0 {
		return ""
	}
	line, _ := noteAfter(body[at:], ask)
	return line
}

// noteAfter returns the first line that follows the phrase in a comment, in
// the comment's own case.
func noteAfter(body, phrase string) (string, bool) {
	at := strings.Index(strings.ToLower(body), strings.ToLower(phrase))
	if phrase == "" || at < 0 {
		return "", false
	}
	rest := strings.TrimLeft(body[min(at+len(phrase), len(body)):], ": \t\r\n*_`\"'")
	line, _, _ := strings.Cut(rest, "\n")
	return strings.TrimSpace(line), true
}

// Release moves an issue off a machine's queue onto the fleet's overflow
// label, and says so in a comment.
func (GH) Release(ctx context.Context, repo string, number int, remove []string, add, comment string) error {
	args := []string{"issue", "edit", strconv.Itoa(number), "--repo", repo, "--add-label", add}
	for _, l := range remove {
		args = append(args, "--remove-label", l)
	}
	for _, step := range [][]string{args, {"issue", "comment", strconv.Itoa(number), "--repo", repo, "--body", comment}} {
		cmd := exec.CommandContext(ctx, "gh", step...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("gh %s %s#%d: %w: %s", step[1], repo, number, err, strings.TrimSpace(stderr.String()))
		}
	}
	return nil
}

// ReleasedPhrase starts the comment of a worker's machine that released an
// issue to the fleet.
const ReleasedPhrase = "Released:"

// CrewReleasePhrase is in the comment of an issue released for the crew of
// its goal: only a crew worker takes it from the fleet's pool.
const CrewReleasePhrase = "for the goal's crew"

// ReleasedForCrew reports whether the issue's last release was for the crew
// of its goal, and no hand-back followed it.
func ReleasedForCrew(issue Issue) bool {
	crew := false
	for _, c := range issue.Comments {
		body := strings.TrimSpace(c.Body)
		switch {
		case strings.HasPrefix(body, ReleasedPhrase):
			crew = strings.Contains(body, CrewReleasePhrase)
		case strings.Contains(strings.ToLower(body), strings.ToLower(config.DefaultHandBack)):
			crew = false
		}
	}
	return crew
}

// ReleasedBy names who released the issue, as in "mini/app", when its last
// release was not followed by a hand-back; "" otherwise.
func ReleasedBy(issue Issue) string {
	by := ""
	for _, c := range issue.Comments {
		body := strings.TrimSpace(c.Body)
		switch {
		case strings.HasPrefix(body, ReleasedPhrase):
			who := strings.TrimSpace(strings.TrimPrefix(body, ReleasedPhrase))
			who, _, _ = strings.Cut(who, ",")
			by = strings.TrimSpace(who)
		case strings.Contains(strings.ToLower(body), strings.ToLower(config.DefaultHandBack)):
			by = ""
		}
	}
	return by
}

// QueueMerge puts the pull request on its way to the merge: into the
// repository's merge queue, or to merge by itself once its required checks
// pass. Then it says so on the issue.
func (GH) QueueMerge(ctx context.Context, repo string, issue, pr int, method, comment string) error {
	for _, step := range [][]string{
		{"pr", "merge", strconv.Itoa(pr), "--repo", repo, "--auto", "--" + method},
		{"issue", "comment", strconv.Itoa(issue), "--repo", repo, "--body", comment},
	} {
		cmd := exec.CommandContext(ctx, "gh", step...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("gh %s %s %s#%s: %w: %s", step[0], step[1], repo, step[2], err, strings.TrimSpace(stderr.String()))
		}
	}
	return nil
}
