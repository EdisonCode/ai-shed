// Package supervisor keeps a machine's workers going while the owner is
// away. It starts each worker's session, checks in when a worker goes quiet
// or has worked a while, and types a short message when that gets work
// moving again.
package supervisor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/edisoncode/ai-shed/internal/backlog"
	"github.com/edisoncode/ai-shed/internal/config"
	"github.com/edisoncode/ai-shed/internal/looks"
	"github.com/edisoncode/ai-shed/internal/pricing"
	"github.com/edisoncode/ai-shed/internal/runlog"
	"github.com/edisoncode/ai-shed/internal/sources"
)

const (
	// settle is how long a window must be silent before the worker counts as
	// idle. It is far below any cache lifetime, so the first check-in on an
	// idle worker always lands while its prompt cache is warm.
	settle = 90 * time.Second
	// queueRecheck is how often a resting worker's queue is looked at for
	// something new. This asks GitHub, not the reviewer.
	queueRecheck = 5 * time.Minute
	// restBesideWork is how long a worker may rest beside an item it can act
	// on, with nothing in hand that it can act on, after the reviewer handed
	// it nothing. Then the supervisor hands the item over itself.
	restBesideWork = 10 * time.Minute
	// A worker that takes maxNudges nudges about the same work, or maxStarts
	// starts, inside loopWindow is not being helped by more of them. Nudges
	// are counted per session and per issue in hand.
	loopWindow = 30 * time.Minute
	maxNudges  = 3
	maxStarts  = 3
	// retryAfter spaces out check-ins after one fails, so a rate limit or a
	// broken reviewer is not hit every tick.
	retryAfter = 10 * time.Minute

	// A limited worker is looked at again a little after its limit resets.
	// When the screen names no reset time, or the reviewer itself is
	// limited, it is looked at again after limitRecheck.
	limitRecheck = 15 * time.Minute
	limitSlack   = time.Minute
	limitLongest = 6 * time.Hour
	// Why a limit is taken to be over before the time the screen named. The
	// reviewer reads these words.
	ownerResumed    = "the owner said the usage limit is over"
	reviewerAnswers = "the reviewer answers again after its own usage limit, which is the same account's"
	screenMoved     = "its screen moved after the limit was seen"

	// accountWorks is why a retry is sent before its backoff is over.
	accountWorks = "another worker was seen working after the error, so the account works"

	terminalLines = 80
	recentKept    = 3

	// BriefFile is the worker's brief, inside its directory so reading it
	// needs no permission.
	BriefFile = ".shed/BRIEF.md"

	startPrompt      = "You are an unattended worker. Read " + BriefFile + " in full and carry it out."
	askPrompt        = "You answer the owner's questions. Read " + BriefFile + " in full, say that you are ready, and wait for a question."
	briefChanged     = "Your brief changed. Read " + BriefFile + " again and follow it."
	briefChangedThen = "Your brief changed. Read " + BriefFile + " again. Then: "
	reorient         = "Your context was cleared. Read " + BriefFile + " first, then check git status, git log and the issue comments to see where the work stands. Then: "
	modelTold        = " The model for this issue is %s."
	// lookOrder hands over an eye check. It is not left to the reviewer's
	// words: a worker that took it for work to build would start a branch.
	lookOrder = "Do the eye check of #%d on staging: %s. Follow the Eye checks section of " + BriefFile + " and change no product code."
	// verifyOrder hands over a verification, for the same reason.
	crewOrder     = "Crew review: pull request #%d of %s#%d, which %s built for the goal you build too. Follow the Crew review section of " + BriefFile + ": review it against the issue and against how your own part uses it, change no code in its branch, and message %s what you find. Start your comment on the issue with `Crew review passed (%s):` or `Crew review: changes (%s):`."
	verifyOrder   = "Verify pull request #%d of #%d at tier %s: follow the Verification section of " + BriefFile + " and change no code. Start your comment on the issue with `Verified (%s):` or `Verification failed (%s):`."
	clearSettling = 2 * time.Second
	// unaskedStart hands over an item that the reviewer did not: the code
	// knows that the worker has nothing else it can act on.
	unaskedStart  = "Start #%d now."
	unaskedWaits  = "Nothing is left for you on #%d until the owner acts. "
	unaskedRework = " It needs rework: %s. Fix that and nothing else."
	unaskedRuled  = " The owner answered its question: read the answer in the issue and go on from there."
	unaskedStack  = " %s: build what is still to do (%s) on a new branch from its branch, and open the next pull request against that branch."
	unaskedOnDep  = " It needs #%d, whose pull request #%d waits for review: build it on a new branch from that pull request's branch, and open its pull request against that branch."

	// TaskDir is where a one-off task's brief is put in the worker's
	// directory, and where the worker writes its report.
	TaskDir    = ".shed/tasks"
	taskReport = ".report.md"
	taskOrder  = "One-off task from the owner, ahead of your queue: read %s in full and carry it out. When it is done, write your report in %s, say so here, and stop."
	// bumpTold goes with the hand-over of an issue the owner put first. It may
	// come from another worker's queue, and a worker holds to its brief.
	bumpTold = " The owner put #%d first in your queue: it is yours even where your brief does not cover it."
	// parkTold goes with the hand-over of an issue whose repository is at
	// its limit of ready pull requests. A draft runs no CI: the work goes
	// on, and its CI waits for room.
	parkTold = " %s: open the pull request of #%d as a draft and do not mark it ready. In the hand-back, name it as `#<number> (draft, " + backlog.ParkedNote + ")`. shed marks the oldest parked draft ready when there is room."
	// backfillTold goes with the hand-over of an issue from a backfill
	// source. Nobody prepared it for a worker.
	backfillTold = " #%d is from the backlog: it is yours even where your brief does not cover it. Check first that it is ready, as the Queue section of " + BriefFile + " says."
	// releasedTold goes with the hand-over of an issue another machine gave
	// up. Its work is started: the plan in the issue, the branch, the pull
	// request.
	releasedTold = " #%d was released by %s, which could not go on with it: it is yours even where your brief does not cover it. Read any plan and progress in the issue, and its branch and pull request if it has them, and go on from where it stands."
)

// retryBackoff is how long a worker whose tool stopped on an API error waits
// before each try to get it going again. An error that outlasts them all
// needs the owner.
var retryBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

// Check-in kinds: why the supervisor looked.
const (
	KindStart    = "start"    // the worker had no window
	KindRestart  = "restart"  // its session had exited to the shell
	KindIdle     = "idle"     // it went quiet
	KindScope    = "scope"    // it has worked a while; is it still in its brief?
	KindQueue    = "queue"    // it was resting and its queue changed
	KindBrief    = "brief"    // its brief was edited
	KindLimit    = "limit"    // its usage limit was due to reset
	KindRecycle  = "recycle"  // the owner asked for a fresh session, or typing could not reach the old one
	KindCapacity = "capacity" // a held hand-over was delivered
	KindHook     = "hook"     // its tool said it waits for a person, or no longer does
	KindTask     = "task"     // it was handed a one-off task from the owner
	KindRetry    = "retry"    // its tool had stopped on an error and it was told to continue
	KindWait     = "wait"     // it waited on its own work for too long
	KindMessages = "messages" // it sent another session too many messages
	KindError    = "error"
)

var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "fish": true, "dash": true, "ksh": true, "-zsh": true, "-bash": true}

type Supervisor struct {
	Machine  config.Machine
	Settings config.Supervisor
	Signals  []config.Signal
	// StandingOrders are the owner's rules for every worker.
	StandingOrders string
	Terminal       Terminal
	Reviewer       Reviewer
	Lister         backlog.Lister
	// Goals counts the issues of a goal label, for goal_labels. Nil leaves
	// goals out of the queue's order.
	Goals GoalCounter
	goals goalCache
	// Merger queues a pull request for its merge. Nil queues nothing.
	Merger Merger
	// Closer closes a finished issue in a repository with close_finished.
	// Nil closes nothing.
	Closer Closer
	// Readier marks a parked draft ready when its repository has room under
	// its limit of ready pull requests. Nil leaves parked drafts parked.
	Readier Readier
	// Train runs the merge train of a repository with merge_train. Nil runs
	// none. Batch builds and closes the batches of a repository with
	// merge_train: batch; nil runs no batch train.
	Train Trainer
	Batch Batcher
	// CI starts again the CI of a ready pull request whose head it skipped.
	// Nil starts none.
	CI CIRestarter
	// Releaser moves the issue of a spent worker onto the account's overflow
	// label. Nil releases nothing.
	Releaser Releaser
	// Claimer puts a worker's queue label on a backfill issue it takes, and
	// QueueLabels are the labels that put an issue in a queue anywhere in
	// the fleet. Claimer may be nil: then no backfill issue is taken.
	Claimer Claimer
	// Cost posts the tokens an issue cost onto the pull request its hand-back
	// named. Nil posts nothing.
	Cost CostPoster
	// Contracts writes on a goal's slice that a contract it uses changed;
	// nil writes nothing.
	Contracts Commenter
	// Account is the account the machine shares, with its weekly budget;
	// nil paces nothing.
	Account *config.Account
	// Prices weighs the tokens in the cost comment and the pace. Nil names
	// tokens only.
	Prices      pricing.Table
	QueueLabels []string
	// Covers says whether an issue of a repository with these labels is in
	// a queue of the fleet, and whether labels can tell. A hold whose
	// blocker no queue covers says so. Nil leaves that out.
	Covers func(repo string, labels []string) (covered, known bool)
	// Filed lists the issues workers opened, for issue_quota. Nil holds
	// none.
	Filed FiledLister
	// Base reads the checks on a default branch, for circuit_breaker. Nil
	// holds nothing.
	Base BaseReader
	// LookSources are the queues of other machines whose eye checks this
	// machine's workers do: those machines have no worker that does them.
	LookSources []config.IssueSource
	// QueuesOf returns the machines whose queue an issue with these labels
	// is in, in fleet order; the first takes it. Nil takes every issue of
	// the machine's own queue.
	QueuesOf func(repo string, labels []string) []string
	// Repos is what the fleet file says about each repository's deploys, and
	// Looks reads the eye checks that merged work still owes. Looks may be
	// nil: then no worker is handed one.
	Repos []config.Repo
	// CrewRepos are the repositories every crew worker of the fleet takes
	// issues from: where a goal's other parts are built.
	CrewRepos []string
	Looks     LookReader
	// EyeCheckRepos are the repositories whose eye checks a worker of the
	// fleet does on staging, after the merge.
	EyeCheckRepos []string
	StateDir      string
	Now           func() time.Time
	// Busy says why the machine has no room for new work, or "" when it
	// has. Nil means it always has room.
	Busy func(ctx context.Context) string
	// Notify tells the owner that a worker has started to need them. It may
	// be nil.
	Notify func(worker, message string)
	// Shells lists the shells a worker's tool started that still run, so a
	// wait on a hung one shows. Nil lists none.
	Shells ShellLister
	// Diffs reads what a pull request changes, to rate its risk tier for a
	// verification or a look's model. Nil verifies nothing, and a look runs
	// on the eye-check model.
	Diffs DiffReader
	// RunDeploy runs a repository's staging deploy command on this machine
	// and returns its output and exit code. Nil deploys nothing.
	RunDeploy func(ctx context.Context, command string) (string, int)
	// Sleep waits for the worker's terminal to take a command.
	Sleep func(time.Duration)
	Logf  func(format string, args ...any)

	workers map[string]*workerState
	// busySince is when the machine was first found busy without a break,
	// and lastShed when it last gave unstarted work to the fleet.
	busySince, lastShed time.Time
	// crewBusySince is when every builder here was first found with work in
	// hand while a goal's slice waited, and lastCrewShed when the machine
	// last gave such a slice to its crew elsewhere.
	crewBusySince, lastCrewShed time.Time
	// lastGoalCheck is when the machine last looked for goals whose slices
	// have all closed.
	lastGoalCheck time.Time
	// lookError is the last failure to read the looks, so that it is logged
	// once and not at every queue check.
	lookError string
	// prsUnread is, by repository, why its pull requests could not be read
	// at the last queue check, so that it is logged once.
	prsUnread map[string]string
	// blockedTold holds the blocked looks the owner was told of.
	blockedTold map[string]bool
	// lowTold holds the queues the owner was told are short, by their
	// sources.
	lowTold map[string]bool
	// pace is the last reading of the weekly pace, made at paceAt.
	pace   runlog.Pace
	paceAt time.Time
	// mergeQueued holds the pull requests this agent queued for merge.
	mergeQueued map[string]bool
	// trains holds where each repository's merge train stands.
	trains map[string]*train
	// batches holds where each repository's batch train stands.
	batches map[string]*batchTrain
	// ciRestarted holds the pull request heads whose CI was started again,
	// as repo#pr@sha: each is started once.
	ciRestarted map[string]bool
	// reserved holds work kept for the worker that has its code open, by
	// repo#number.
	reserved map[string]reservation
	// broken holds the red default branches of repositories with
	// circuit_breaker, breakerRead when each was last read, and
	// healthQueued the health tasks given.
	broken       map[string]backlog.BaseState
	breakerRead  map[string]time.Time
	healthQueued map[string]bool
	// closeChecked holds when GitHub was last asked whether a finished
	// issue may close, and closed the issues shed closed.
	closeChecked map[string]time.Time
	closed       map[string]bool
	// filed holds, per repository with issue_quota, which issues workers
	// opened past their day's quota.
	filed map[string]filedState
	// unparked holds the parked drafts this agent marked ready, by
	// "owner/repo#pr": the issue lists may show them as drafts a while yet.
	unparked map[string]bool
	// diffs keeps the pull request diffs read for a risk tier.
	diffs map[string]keptDiff
	// crew holds the open issues of each goal in each crew repository.
	crew map[string]crewRead
	// deploys holds where each repository's staging deploy stands.
	deploys map[string]*deployState
	// wasPaused is whether the last tick found the machine paused, so that
	// a pause is logged when it starts and when it ends.
	wasPaused bool
}

// Claimer marks an issue as taken by putting a label on it.
type Claimer interface {
	// Claim puts the label on the issue, and takes off remove, the label of
	// the pool it was taken from, when there is one.
	Claim(ctx context.Context, repo string, number int, label, remove string) error
}

// CostPoster writes the token-cost comment on a pull request, creating it
// or replacing the one shed posted before.
type CostPoster interface {
	PostCost(ctx context.Context, repo string, pr int, body string) error
	// PostMarked creates a comment on an issue, or replaces the one that
	// carries the same marker.
	PostMarked(ctx context.Context, repo string, number int, marker, body string) error
}

// LookReader reads the eye checks a repository's merged work still owes.
type LookReader interface {
	Read(ctx context.Context, repo config.Repo, sources []config.IssueSource, open []backlog.Issue, signals []config.Signal) (looks.Report, error)
}

// workerState is what the supervisor remembers between ticks. A new agent
// rebuilds it from the check-in log, so a restart or a reloaded fleet file
// costs a working worker nothing: no extra review and no repeated message.
type workerState struct {
	briefChecked bool
	// remoteChecked is when the screen was last read for a lost Remote
	// Control.
	remoteChecked time.Time
	// messagesTold is when the worker was told to stop messaging a session,
	// by session, and messagesStuck the sessions it went on messaging after.
	messagesTold  map[string]time.Time
	messagesStuck map[string]bool
	// contextSince is when the worker's context was last emptied: calls
	// before it say nothing of the context it carries now.
	contextSince time.Time
	// held is a hand-over that waits for the machine to have room.
	held *heldHandOver
	// limitedUntil is set while the worker is at a usage limit. Nothing is
	// reviewed or typed before then.
	limitedUntil time.Time
	// limitOver says why a limit the worker was at is taken to be over
	// early. The next review is told, since the screen still shows the limit.
	limitOver string
	// reviewerLimited is set while the last try to review the worker failed
	// on the reviewer's own usage limit.
	reviewerLimited bool
	// retryAt is set while the worker's tool sits at an API error: it is when
	// the worker is told retryMessage. retries counts the tries that were
	// sent and did not end the error.
	retryAt      time.Time
	retryMessage string
	retries      int
	// briefStale is set when the brief changed while the worker had an issue
	// in hand. It is told with the next message, not in the middle of work.
	briefStale bool
	// needsSince is when the worker started to need the owner, and
	// needsCheckin the check-in that said so; reminded is set once the owner
	// was reminded of it.
	needsSince   time.Time
	needsCheckin runlog.Checkin
	reminded     bool
	lastReview   time.Time
	// reviewedActivity is the window's activity time at the last review. An
	// idle worker is reviewed once per silence, not once per tick.
	reviewedActivity time.Time
	lastQueueCheck   time.Time
	queueSeen        string
	nudges           []time.Time
	starts           []time.Time
	gaveUpStarting   bool
	notBefore        time.Time
	lastError        string
	// model is the model the worker was last switched to; empty when unknown.
	model string
	// issue is the issue the worker was last handed; 0 when it has had none
	// since its session started.
	issue int
	// look is set when that issue was handed over for an eye check, and
	// verify when it was handed over to verify its pull request.
	look   bool
	verify bool
	// repo is the repository of that issue; "" when the log does not say.
	repo string
	// releaseAfter holds back another try to release the issue after one
	// could not be made.
	releaseAfter time.Time
	// task is the one-off task it was handed and has not finished; "" for
	// none. worked is set once the session has been handed any work.
	task   string
	worked bool
	// markSeen is the time of the last mark of its tool that was acted on,
	// and waiting is set while that mark says it waits for a person.
	markSeen time.Time
	waiting  bool
	// feedbackTold is set while the owner has been told of the feedback-draft
	// prompt on the worker's screen.
	feedbackTold bool
	// doneSince is when the worker was first found with nothing it can act
	// on; zero while it has work. noWorkTold is set once the owner was told.
	doneSince  time.Time
	noWorkTold bool
	// restTold is the worker's last output when the owner was told that it
	// rests beside work it can act on: they are told once per silence.
	restTold time.Time
	// waits counts the times in the issue in hand that the worker was told
	// it had waited on its own work too long; the next time it is stuck.
	waits int
	// shellCPU is the CPU time of each shell at the last listing, by pid, so
	// a shell that has stopped making progress shows.
	shellCPU map[int]shellSeen
	recent   []runlog.Checkin
}

// nextUnasked returns the item to hand a worker that has nothing in hand it
// can act on: the first workable item of its queue. It has something in hand
// while it works a one-off task, while its issue is workable, and while the
// owner may still answer the question of its issue.
func (st *workerState) nextUnasked(queue []QueueItem, now time.Time) (QueueItem, bool) {
	if st.task != "" {
		return QueueItem{}, false
	}
	if item, inHand := find(queue, st.issue); inHand && (item.Workable() || now.Before(item.ParksAt)) {
		return QueueItem{}, false
	}
	i := slices.IndexFunc(queue, QueueItem.Workable)
	if i < 0 {
		return QueueItem{}, false
	}
	return queue[i], true
}

// unaskedOrder is the message that hands over an item the reviewer did not.
// waits says that the issue in hand is still open and waits on the owner.
func unaskedOrder(inHand int, waits bool, next QueueItem) string {
	order := fmt.Sprintf(unaskedStart, next.Number)
	if waits {
		order = fmt.Sprintf(unaskedWaits, inHand) + order
	}
	switch {
	case next.Rework != "":
		order += fmt.Sprintf(unaskedRework, next.Rework)
	case next.Stack != "":
		order += fmt.Sprintf(unaskedStack, capitalize(next.Stack), strings.Join(next.Remaining, "; "))
	case next.StackOn != "":
		order += fmt.Sprintf(unaskedOnDep, next.StackDep, next.StackPR)
	case next.Ruled:
		order += unaskedRuled
	}
	if next.Elsewhere != "" {
		order += " It " + next.Elsewhere + "."
	}
	return order
}

// unaskedReason says why an item was handed over without the reviewer: what
// the worker had in hand, why nothing is left in it, and what it was given.
// item is the queue item of the issue in hand; found is false when the
// issue is not in the queue any more.
func unaskedReason(idle time.Duration, last string, inHand int, item QueueItem, found bool, next int) string {
	had := "with no issue in hand"
	if inHand != 0 {
		var why string
		switch {
		case !found:
			why = "it is not in the queue: closed or finished"
		case item.Blocked != "":
			why = item.Blocked
		case len(item.Waiting) > 0:
			why = "it waits on the owner: " + strings.Join(item.Waiting, ", ")
		case item.Paced != "":
			why = item.Paced
		default:
			why = "its time for an answer ran out"
		}
		had = fmt.Sprintf("with nothing it can act on in #%d (%s)", inHand, why)
	}
	return fmt.Sprintf("it rested %s %s, after a check-in that found it %s; handed #%d over without the reviewer", spell(idle.Truncate(time.Minute)), had, last, next)
}

// handsOver reports whether a nudge that names this queue item gives the
// worker new work. A nudge may name the issue the worker is already on. An
// eye check of work it built earlier and still has in hand is new work.
func (st *workerState) handsOver(issue int, item QueueItem) bool {
	return issue != 0 && (issue != st.issue || (item.Look != "") != st.look || (item.Verify != "") != st.verify)
}

// noted keeps what a check-in says about how long the worker has had no
// work. A check-in that says nothing new of the worker leaves it as it is.
func (st *workerState) noted(c runlog.Checkin) {
	if _, needs := needsOwner[c.Verdict]; !needs {
		st.needsSince, st.reminded = time.Time{}, false
	} else if st.needsSince.IsZero() {
		st.needsSince, st.needsCheckin, st.reminded = c.Time, c, false
	}
	switch {
	case c.Verdict == runlog.VerdictDone && st.doneSince.IsZero():
		st.doneSince = c.Time
	case c.Verdict == runlog.VerdictDone, c.Kind == KindBrief, c.Kind == KindHook, c.Kind == KindError:
	default:
		st.doneSince, st.noWorkTold = time.Time{}, false
	}
}

// lastVerdict is the verdict of the worker's latest check-in.
func (st *workerState) lastVerdict() string {
	if len(st.recent) == 0 {
		return ""
	}
	return st.recent[len(st.recent)-1].Verdict
}

// lastSent returns the last message typed into the worker; "" for none. The
// command that starts its session is not one: the tool was not running yet.
func (st *workerState) lastSent() string {
	for _, c := range slices.Backward(st.recent) {
		if c.Sent {
			if c.Verdict == runlog.VerdictStarted {
				return ""
			}
			return c.Message
		}
	}
	return ""
}

// submittedSinceSent reports whether Enter was already pressed for the last
// message sent to the worker.
func (st *workerState) submittedSinceSent() bool {
	for _, c := range slices.Backward(st.recent) {
		if c.Verdict == runlog.VerdictUnsent {
			return true
		}
		if c.Sent {
			return false
		}
	}
	return false
}

// heldHandOver is a hand-over the reviewer chose that was not delivered
// because the machine was busy.
type heldHandOver struct {
	verdict Verdict
	since   time.Time
	// backfill is set when the issue comes from a backfill source: work any
	// machine of the fleet may take. It waits for room however long that
	// takes, so a machine with room takes it first.
	backfill bool
	// activity is the worker's last output when the hand-over was chosen. If
	// the screen has changed since, the choice is out of date.
	activity time.Time
}

// Tick checks every worker once. A failure on one worker is recorded and
// does not stop the others.
func (s *Supervisor) Tick(ctx context.Context) {
	if s.paused() {
		return
	}
	if s.workers == nil {
		s.workers = make(map[string]*workerState)
	}
	// Every worker's state is known before any is checked: the end of one
	// worker's limit may end the others' holds.
	for _, w := range s.Machine.Workers {
		if s.workers[w.Name] == nil {
			s.workers[w.Name] = s.recover(w.Name)
		}
	}
	for _, w := range s.Machine.Workers {
		st := s.workers[w.Name]
		now := s.Now()
		s.remind(w, st, now)
		s.resume(w.Name, st, now)
		if now.Before(st.notBefore) {
			continue
		}
		err := s.check(ctx, w, st, now)
		if err == nil {
			st.lastError = ""
			continue
		}
		// The agent is stopping or reloading. A check it cut short is not a
		// failure of the worker.
		if ctx.Err() != nil {
			return
		}
		// A session that typing cannot reach is ended at once: left as it
		// is, the worker idles with its next message unsent.
		var stuck stuckInput
		if errors.As(err, &stuck) {
			if err = s.endStuck(w, st, now, stuck.Error()); err == nil {
				st.lastError = ""
				continue
			}
		}
		c := runlog.Checkin{Time: now, Worker: w.Name, Kind: KindError, Verdict: runlog.VerdictError, Reason: err.Error()}
		st.notBefore = now.Add(retryAfter)
		if gitHubLimit(strings.ToLower(err.Error())) {
			c.Reason = fmt.Sprintf("GitHub's API rate limit stopped the read of its queue; shed reads it again in %s, and the worker's session goes on: %s", spell(retryAfter), err.Error())
		}
		// A reviewer at its usage limit is not a fault and needs nobody: the
		// worker is simply not looked at until the limit may have reset.
		if isLimit(err) {
			st.notBefore, st.reviewerLimited = now.Add(limitRecheck), true
			c.Kind, c.Verdict, c.Until = KindLimit, runlog.VerdictLimited, st.notBefore
			c.Reason = "the reviewer is at its usage limit: " + err.Error()
			c.Limit = limitKind(err.Error())
		}
		// The same failure is recorded once, not every retry.
		if err.Error() != st.lastError {
			st.lastError = err.Error()
			s.record(st, c)
		}
	}
	s.shedQueue(ctx, s.Now())
	s.shedCrewSlices(ctx, s.Now())
	s.tellConsumers(ctx)
	s.offerGoalChecks(ctx, s.Now())
}

// paused reports whether the owner paused the machine. While it is paused
// nothing is typed into a worker: no hand-over, no nudge, no start. A worker
// goes on with the turn it is in and then waits. When the pause is over the
// next tick finds each worker as it is and carries on from there.
func (s *Supervisor) paused() bool {
	until, paused := runlog.PausedUntil(s.StateDir, s.Now())
	if paused != s.wasPaused {
		s.wasPaused = paused
		if paused {
			s.Logf("the owner paused the machine until %s: nothing is handed out and nobody is nudged", until.Format("15:04:05"))
		} else {
			s.Logf("the pause is over")
		}
	}
	return paused
}

func (s *Supervisor) check(ctx context.Context, w config.Worker, st *workerState, now time.Time) error {
	obs, err := s.Terminal.Observe(w.Name)
	if err != nil {
		return err
	}
	if !obs.Exists || shells[obs.Command] {
		return s.start(w, st, obs.Exists, now)
	}
	st.gaveUpStarting = false

	if !st.briefChecked {
		changed, err := s.writeBrief(w)
		if err != nil {
			return err
		}
		st.briefChecked = true
		switch {
		case !changed:
		case st.issue != 0:
			st.briefStale = true
			s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: KindBrief, Verdict: runlog.VerdictOnTrack,
				Reason: fmt.Sprintf("the brief was edited; it is on #%d and will be told with its next message", st.issue)})
		default:
			if err := s.Terminal.Send(w.Name, briefChanged); err != nil {
				return err
			}
			s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: KindBrief, Verdict: runlog.VerdictNudge, Reason: "the brief was edited", Message: briefChanged, Sent: true})
			return nil
		}
	}

	// A fresh session was asked for. It waits for the issue in hand unless
	// the owner said now. A worker that was last found done has handed that
	// issue back: nothing is in progress.
	if pending, immediately := s.recycleRequested(w.Name); pending && (immediately || (st.issue == 0 && st.task == "") || st.lastVerdict() == runlog.VerdictDone) {
		return s.recycle(w, st, now)
	}

	// A worker that answers the owner's questions is in a conversation with
	// the owner. Its session is kept running and its brief kept current;
	// nothing else is typed into it, and no reviewer reads it.
	if w.Ask {
		return nil
	}

	// The worker's tool may say what state it is in. What it says needs no
	// reviewer to read the screen.
	mark, _ := runlog.ReadMark(s.StateDir, w.Name)
	toolState := mark.StateAt(obs.LastActivity)
	if toolState == runlog.MarkWaiting {
		// Nothing moves until a person answers, whatever the queue holds.
		if mark.Time.After(st.markSeen) {
			st.markSeen, st.waiting = mark.Time, true
			reason := "its tool waits for a person"
			if mark.Detail != "" {
				reason += ": " + mark.Detail
			}
			s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: KindHook, Verdict: runlog.VerdictNeedsOwner, Reason: reason})
		}
		return nil
	}
	if st.waiting {
		st.waiting = false
		s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: KindHook, Verdict: runlog.VerdictOnTrack, Reason: "its tool no longer waits for a person: the screen moved on"})
	}

	// Two sessions that answer each other can go on without end.
	if acted, err := s.messageLoop(w, st, now); acted || err != nil {
		return err
	}

	// Peers on other machines reach the worker only through Remote Control.
	if typed, err := s.watchRemote(w, st, obs, now, toolState); typed || err != nil {
		return err
	}

	if st.held != nil {
		if !obs.LastActivity.Equal(st.held.activity) {
			// The worker did something. What was chosen for it is out of date.
			st.held = nil
		} else {
			reason, waited := s.busy(ctx), now.Sub(st.held.since)
			switch {
			case reason == "":
				return s.release(ctx, w, st, obs, now, fmt.Sprintf("the machine has room again after %s", waited.Round(time.Second)))
			case waited >= s.Machine.Capacity.MaxWaitOrDefault() && !st.held.backfill:
				// Resist, not refuse: a machine that never goes quiet must
				// not starve its workers.
				return s.release(ctx, w, st, obs, now, fmt.Sprintf("handed over after waiting %s, although: %s", waited.Round(time.Second), reason))
			}
			return nil
		}
	}

	// A worker that cannot go on for days gives its issue to the fleet,
	// whatever else holds it.
	if s.maybeRelease(ctx, w, st, now, toolState) {
		return nil
	}

	if !st.retryAt.IsZero() {
		switch why := s.retryNow(w, st, obs, now); {
		case !obs.LastActivity.Equal(st.reviewedActivity):
			// It went on by itself, or somebody typed. It is reviewed like
			// any worker.
			st.retryAt = time.Time{}
		case why == "":
			return nil
		default:
			return s.retry(w, st, obs, now, why)
		}
	}

	idle := now.Sub(obs.LastActivity)
	// A resting worker has nothing in progress: a one-off task that waits
	// for it is handed over at once. No reviewer is needed to see that.
	if idle >= settle && toolState != runlog.MarkWorking && st.lastVerdict() == runlog.VerdictDone {
		if task, ok := s.pendingTask(ctx, w, st, now); ok {
			return s.deliverTask(w, st, obs, now, task)
		}
	}
	switch {
	case now.Before(st.limitedUntil) && obs.LastActivity.After(st.reviewedActivity):
		// A worker at its limit prints nothing. It printed, so the limit ended
		// before the time its screen named, or somebody typed into it. Either
		// way it is looked at again like any worker.
		s.dropHold(w.Name, st, now, screenMoved)
		return nil
	case now.Before(st.limitedUntil):
		return nil
	case !st.limitedUntil.IsZero() || (st.limitOver != "" && idle >= settle && toolState != runlog.MarkWorking):
		// The limit was due to reset, or something said it is over. The
		// screen has not changed, so only this makes the supervisor look again.
		return s.review(ctx, w, st, obs, now, KindLimit, nil)
	case idle < settle || toolState == runlog.MarkWorking:
		// A turn in progress may print nothing for a long time: a test run, a
		// build. It is busy, not idle.
		if now.Sub(st.lastReview) < s.Settings.ScopeEveryOrDefault() {
			return nil
		}
		return s.review(ctx, w, st, obs, now, KindScope, nil)
	case !obs.LastActivity.Equal(st.reviewedActivity):
		return s.review(ctx, w, st, obs, now, KindIdle, nil)
	case s.waitedTooLong(st, idle):
		return s.ownWaitOver(w, st, obs, now, idle)
	case now.Sub(st.lastQueueCheck) >= queueRecheck:
		// The worker is resting after a review. Only new work wakes it.
		queue, err := s.queue(ctx, w)
		if err != nil {
			return err
		}
		st.lastQueueCheck = now
		s.tellStarved(w, st, queue, now)
		seen := fingerprint(queue)
		// Nothing to hand over: the last workable item was closed, or went
		// to another worker. That needs no review.
		if !slices.ContainsFunc(queue, QueueItem.Workable) {
			st.queueSeen = seen
			return nil
		}
		// The queue changed, or the owner did not answer in time: the issue
		// in hand is parked, and the worker takes the next one.
		if item, inHand := find(queue, st.issue); seen != st.queueSeen || (inHand && item.parkedSince(st.lastReview, now)) {
			return s.review(ctx, w, st, obs, now, KindQueue, queue)
		}
		// The reviewer was asked and handed over nothing. One wrong answer
		// must not hold a worker until its queue changes.
		last := st.lastVerdict()
		if next, ok := st.nextUnasked(queue, now); ok && idle >= restBesideWork && (last == runlog.VerdictOnTrack || last == runlog.VerdictDone) {
			held, waits := find(queue, st.issue)
			reason := unaskedReason(idle, last, st.issue, held, waits, next.Number)
			order := Verdict{Verdict: runlog.VerdictNudge, Issue: next.Number, Message: unaskedOrder(st.issue, waits, next), Reason: reason}
			return s.act(ctx, w, st, obs, now, KindQueue, queue, order)
		}
		// The code cannot hand over an issue the worker already has. A rest
		// beside it that lasts is told to the owner, once per silence.
		if after := s.Settings.NoWorkAfterOrZero(); last == runlog.VerdictOnTrack && after > 0 && idle >= after && s.Notify != nil && !obs.LastActivity.Equal(st.restTold) {
			st.restTold = obs.LastActivity
			first := queue[slices.IndexFunc(queue, QueueItem.Workable)]
			s.Notify(w.Name, fmt.Sprintf("%s: worker %s has rested %s beside work it can act on, #%d first; the reviewer finds it on track", s.Machine.Name, w.Name, spell(idle.Truncate(time.Minute)), first.Number))
		}
		// It may wait on something of its own beside work it can act on. It
		// is looked at again as often as a busy worker.
		if last == runlog.VerdictOnTrack && now.Sub(st.lastReview) >= s.Settings.ScopeEveryOrDefault() {
			return s.review(ctx, w, st, obs, now, KindQueue, queue)
		}
	}
	return nil
}

// start opens the worker's window if needed and starts its session.
func (s *Supervisor) start(w config.Worker, st *workerState, windowExists bool, now time.Time) error {
	st.starts = within(st.starts, now)
	if len(st.starts) >= maxStarts {
		if !st.gaveUpStarting {
			st.gaveUpStarting = true
			s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: KindRestart, Verdict: runlog.VerdictStuck,
				Reason: fmt.Sprintf("its session ended %d times in %s; not starting it again", maxStarts, loopWindow)})
		}
		return nil
	}
	if _, err := s.writeBrief(w); err != nil {
		return err
	}
	st.briefChecked = true
	s.recordContext(w)
	s.returnTask(w, st)
	kind := KindRestart
	if !windowExists {
		kind = KindStart
		if err := s.Terminal.Open(w.Name, expandHome(w.Dir)); err != nil {
			return err
		}
	}
	prompt := startPrompt
	if w.Ask {
		prompt = askPrompt
	}
	command := envPrefix(w.Env) + s.Machine.Capacity.NicePrefix() + sessionCommand(w) + " " + shellQuote(prompt)
	if err := s.Terminal.Send(w.Name, command); err != nil {
		return err
	}
	st.starts = append(st.starts, now)
	st.lastReview, st.model, st.issue, st.look, st.verify, st.worked = now, "", 0, false, false, false
	// The last session's tool said nothing about this one.
	if err := runlog.RemoveMark(s.StateDir, w.Name); err != nil {
		return err
	}
	st.waiting = false
	// What did not help the last session says nothing about this one.
	st.nudges, st.waits = nil, 0
	st.contextSince = now
	s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: kind, Verdict: runlog.VerdictStarted, Message: command, Sent: true})
	return nil
}

// review asks the reviewer about one worker and acts on the verdict.
func (s *Supervisor) review(ctx context.Context, w config.Worker, st *workerState, obs Observation, now time.Time, kind string, queue []QueueItem) error {
	if queue == nil {
		var err error
		if queue, err = s.queue(ctx, w); err != nil {
			return err
		}
	}
	terminal, err := s.Terminal.Capture(w.Name, terminalLines)
	if err != nil {
		return err
	}
	idle := now.Sub(obs.LastActivity)
	if feedbackDraftPrompt(terminal) {
		// Said once: the worker idles until a person answers, so the reviewer
		// has nothing to add and the same line each check would be noise.
		if !st.feedbackTold {
			st.feedbackTold = true
			s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: kind, Verdict: runlog.VerdictNeedsOwner, Reason: feedbackDraftFix})
		}
		return nil
	}
	st.feedbackTold = false
	// A reviewer that was limited and reads this is past its limit.
	if st.reviewerLimited && st.limitOver == "" {
		st.limitOver = reviewerAnswers
	}
	if msg := st.lastSent(); msg != "" && stackedInput(terminal, msg) {
		// Enter would send the message with whatever is typed before it.
		return s.endStuck(w, st, now, "the message it was sent sits typed behind other text in its input box, and no turn started")
	}
	if msg := st.lastSent(); msg != "" && unsentInput(terminal, msg) {
		// The supervisor knows what it typed: no reviewer is needed to see
		// that it was not sent. A message still there after one Enter
		// needs the owner.
		return s.act(ctx, w, st, obs, now, kind, queue, Verdict{Verdict: runlog.VerdictUnsent, Reason: "the message it was sent sits typed in its input box, and no turn started"})
	}
	in := ReviewInput{Worker: w.Name, Brief: s.scope(w), Queue: queue, Recent: st.recent, Terminal: terminal, Now: now, LimitedUntil: st.limitedUntil, LimitOver: st.limitOver, InHand: st.issue}
	if st.task != "" {
		in.Task = st.task
		in.TaskBrief, _ = runlog.TakenTask(s.StateDir, st.task)
	}
	if idle >= settle {
		in.Idle = idle
		mark, _ := runlog.ReadMark(s.StateDir, w.Name)
		in.InTurn = mark.StateAt(obs.LastActivity) == runlog.MarkWorking
		in.Shells = s.listShells(w, st, now)
	}
	verdict, err := s.Reviewer.Review(ctx, Prompt(in))
	if err != nil {
		return err
	}
	if verdict.Verdict == runlog.VerdictLimited {
		verdict.Limit = limitKind(terminal)
	}
	st.limitOver = ""
	if st.reviewerLimited {
		// The workers run on the reviewer's account. Its limit is over, so
		// theirs is, whatever time their screens named.
		st.reviewerLimited = false
		for _, other := range s.Machine.Workers {
			if held := s.workers[other.Name]; other.Name != w.Name && held != nil && !held.limitedUntil.IsZero() {
				held.limitOver = reviewerAnswers
				s.dropHold(other.Name, held, now, reviewerAnswers)
			}
		}
	}
	return s.act(ctx, w, st, obs, now, kind, queue, verdict)
}

// act carries out a verdict on a worker: the reviewer's, or a hand-over the
// supervisor chose itself.
func (s *Supervisor) act(ctx context.Context, w config.Worker, st *workerState, obs Observation, now time.Time, kind string, queue []QueueItem, verdict Verdict) error {
	// Before this check-in changes what is in hand. A hand-back already on
	// the issue is posted now; the next issue has not been given yet.
	s.postCost(ctx, w, st, queue)
	idle := now.Sub(obs.LastActivity)
	// The worker has reached a point where nothing is in progress: it is done,
	// or it is about to be given another issue. A fresh session that was
	// asked for starts here; the hand-over happens in the new session.
	item, inQueue := find(queue, verdict.Issue)
	// Nothing is in progress when the worker is done or is about to be given
	// another issue. A one-off task in hand is over then, and one that waits
	// for the worker comes before the issue the reviewer chose.
	atRest := verdict.Verdict == runlog.VerdictDone || (verdict.Verdict == runlog.VerdictNudge && st.handsOver(verdict.Issue, item))
	if atRest {
		// What it had is over: an eye check, a verification, a pass with no
		// pull request or a task has no cost comment of its own.
		s.postItemCost(ctx, w, st, queue)
		st.task = ""
	}
	if pending, _ := s.recycleRequested(w.Name); pending {
		handOver := verdict.Verdict == runlog.VerdictNudge && st.handsOver(verdict.Issue, item)
		if handOver || verdict.Verdict == runlog.VerdictDone {
			return s.recycle(w, st, now)
		}
	}
	if verdict.Issue != 0 && !inQueue {
		// Another worker may have it in hand, or the reviewer made it up.
		return fmt.Errorf("the reviewer handed over #%d, which is not in this worker's queue", verdict.Issue)
	}
	if atRest {
		if task, ok := s.pendingTask(ctx, w, st, now); ok {
			return s.deliverTask(w, st, obs, now, task)
		}
	}
	st.lastReview, st.reviewedActivity = now, obs.LastActivity
	st.lastQueueCheck, st.queueSeen = now, fingerprint(queue)
	s.tellStarved(w, st, queue, now)

	c := runlog.Checkin{Time: now, Worker: w.Name, Kind: kind, Verdict: verdict.Verdict, Reason: verdict.Reason,
		Activity: obs.LastActivity, Queue: st.queueSeen}
	st.limitedUntil = time.Time{}
	if verdict.Verdict == runlog.VerdictLimited {
		wait := limitRecheck
		if verdict.ResumeInMinutes > 0 {
			wait = min(time.Duration(verdict.ResumeInMinutes)*time.Minute+limitSlack, limitLongest)
		}
		st.limitedUntil = now.Add(wait)
		c.Until = st.limitedUntil
		c.Limit = verdict.Limit
		if verdict.ResumeInMinutes > 0 {
			c.Resets = now.Add(time.Duration(verdict.ResumeInMinutes) * time.Minute)
		}
	}
	switch {
	case verdict.Verdict != runlog.VerdictToolError:
		st.retries = 0
	case st.retries >= len(retryBackoff):
		c.Kind, c.Verdict = KindRetry, runlog.VerdictNeedsOwner
		c.Reason = fmt.Sprintf("its tool still stops on an error after %d retries: %s", st.retries, verdict.Reason)
	default:
		wait := retryBackoff[st.retries]
		st.retryAt, st.retryMessage = now.Add(wait), verdict.Message
		c.Until, c.Message = st.retryAt, verdict.Message
		c.Reason = fmt.Sprintf("%s; retry %d of %d in %s", verdict.Reason, st.retries+1, len(retryBackoff), spell(wait))
	}
	if verdict.Verdict == runlog.VerdictUnsent && st.submittedSinceSent() {
		// Enter did not send it; nothing more typed into this session will.
		return s.endStuck(w, st, now, "its message still sat unsent after one Enter: "+verdict.Reason)
	}
	if verdict.Verdict == runlog.VerdictUnsent {
		if err := s.submit(w, st, &c); err != nil {
			return err
		}
	}
	if verdict.Verdict == runlog.VerdictNudge {
		// A different issue is a hand-over: new work for the machine. It is
		// held while the machine is busy with something else.
		handOver := st.handsOver(verdict.Issue, item)
		if reason := s.busy(ctx); handOver && reason != "" {
			st.held = &heldHandOver{verdict: verdict, since: now, activity: obs.LastActivity, backfill: item.Backfill}
			c.Verdict, c.Issue = runlog.VerdictHeld, verdict.Issue
			c.Reason = fmt.Sprintf("#%d is held for this worker: %s", verdict.Issue, reason)
		} else if err := s.deliver(ctx, w, st, now, idle, kind, verdict, item, &c); err != nil {
			return err
		}
	}
	s.record(st, c)
	return nil
}

// submit sends the message that sits unsent in the worker's input, once. The
// next tick looks at the worker again, to see that its turn started.
func (s *Supervisor) submit(w config.Worker, st *workerState, c *runlog.Checkin) error {
	if err := s.Terminal.Submit(w.Name); err != nil {
		return err
	}
	c.Reason += "; Enter was pressed once to send it"
	st.reviewedActivity = time.Time{}
	return nil
}

// deliver types a nudge into the worker, unless nudges have stopped helping.
// It fills in the check-in with what was sent.
func (s *Supervisor) deliver(ctx context.Context, w config.Worker, st *workerState, now time.Time, idle time.Duration, kind string, verdict Verdict, item QueueItem, c *runlog.Checkin) error {
	// A hand-over means the worker is done with what it had: the nudges
	// before it got it moving. Only nudges about the same work, one after
	// the other, show a worker that is not helped by more of them.
	newIssue := st.handsOver(verdict.Issue, item)
	if newIssue {
		st.nudges, st.waits = nil, 0
	}
	st.nudges = within(st.nudges, now)
	if len(st.nudges) >= maxNudges {
		c.Verdict = runlog.VerdictStuck
		c.Reason = fmt.Sprintf("%d nudges in %s did not get it moving; the next would have been: %s", maxNudges, loopWindow, verdict.Message)
		return nil
	}
	// A context is worth keeping only while it is warm and still about
	// the work in hand. Past the cache lifetime it is read again at
	// full price; a change of model empties the cache too; and a
	// worker set to start each issue fresh should not carry the last
	// issue into the next. A usage limit is the same: the wait is what
	// makes the cache cold, and the branch and the issue hold the work.
	// In each case a cleared context that re-reads the brief costs less.
	c.Cold = idle > s.Settings.CacheTTLOrDefault()
	if newIssue && item.Backfill {
		// The label comes first: an issue that was handed over and not
		// marked could be taken by another machine too.
		if err := s.Claimer.Claim(ctx, item.Repo, item.Number, item.claim, item.unclaim); err != nil {
			return err
		}
		c.Backfill = true
	}
	if newIssue && item.Look != "" {
		verdict.Message, c.Look = fmt.Sprintf(lookOrder, verdict.Issue, item.Look), true
	}
	if newIssue && item.Verify != "" {
		verdict.Message, c.Verify = fmt.Sprintf(verifyOrder, item.VerifyPR, verdict.Issue, item.Verify, item.Tier, item.Tier), true
		if item.CrewReview != "" {
			verdict.Message = fmt.Sprintf(crewOrder, item.VerifyPR, item.Repo, verdict.Issue, item.CrewReview, item.CrewReview, item.Tier, item.Tier)
		}
	}
	c.Message, c.Issue, c.Repo = verdict.Message, verdict.Issue, item.Repo
	model := item.Model
	c.Rework = item.Rework
	if item.Rework != "" {
		c.Head = item.head
	}
	apply := cmp.Or(item.Apply, s.Settings.Models.Apply)
	tellOnly := apply == config.ModelTell
	switchModel := newIssue && !tellOnly && model != "" && model != st.model
	// A told issue after a switched one: the session goes back to the
	// model it orchestrates on.
	session := s.Settings.Models.Session
	backToSession := newIssue && tellOnly && session != "" && st.model != "" && st.model != session
	if backToSession {
		switchModel, model = true, session
	}
	// The first issue of a session lands on a context that is
	// already empty.
	// A verification starts from nothing: it judges the work on its own
	// evidence, not on a conversation that built something else.
	// Its own follow-on keeps the context that knows its code.
	// A crew review keeps it: the reviewer reads with what it knows of its
	// own part of the goal.
	fresh := newIssue && ((w.FreshPerIssue && st.worked && !item.affine) || (item.Verify != "" && item.CrewReview == ""))
	coldClear := c.Cold && s.Settings.ClearWhenCold()
	big := s.contextOver(w, st, idle)
	cleared := switchModel || fresh || coldClear || big > 0
	if big > 0 {
		c.Context = big
		c.Reason += fmt.Sprintf("; its context had grown to %s tokens, so it was cleared", spellCount(big))
	}
	if cleared {
		st.contextSince = now
	}
	switch {
	case cleared:
		if err := s.command(w, s.Settings.ClearCommandOrDefault()); err != nil {
			return err
		}
		// This message already sends the worker back to its brief.
		c.Message = reorient + verdict.Message
	case st.briefStale:
		c.Message = briefChangedThen + verdict.Message
	}
	st.briefStale = false
	if switchModel {
		if err := s.command(w, s.Settings.ModelCommandFor(model)); err != nil {
			return err
		}
		st.model, c.Model = model, model
	}
	if newIssue {
		st.issue, st.look, st.verify, st.repo = verdict.Issue, item.Look != "", item.Verify != "", item.Repo
		st.task, st.worked = "", true
	}
	if tellOnly && item.Model != "" {
		c.Model = item.Model
		c.Message += fmt.Sprintf(modelTold, item.Model)
	}
	if newIssue && item.Bumped {
		c.Message += fmt.Sprintf(bumpTold, verdict.Issue)
	}
	if newIssue && item.Park != "" {
		c.Message += fmt.Sprintf(parkTold, item.Park, verdict.Issue)
	}
	switch {
	case c.Backfill && item.ReleasedBy != "":
		c.Message += fmt.Sprintf(releasedTold, verdict.Issue, item.ReleasedBy)
	case c.Backfill:
		c.Message += fmt.Sprintf(backfillTold, verdict.Issue)
	}
	if err := s.Terminal.Send(w.Name, c.Message); err != nil {
		return err
	}
	c.Sent = true
	st.nudges = append(st.nudges, now)
	return nil
}

// retryNow says why a worker whose tool stopped on an error is told to
// continue now: its backoff is over, or the reviewer found another worker on
// track after the error, so the account works. "" means not yet.
func (s *Supervisor) retryNow(w config.Worker, st *workerState, obs Observation, now time.Time) string {
	if !now.Before(st.retryAt) {
		return "the wait after its tool's error is over"
	}
	for _, other := range s.Machine.Workers {
		ost := s.workers[other.Name]
		if other.Name == w.Name || ost == nil || len(ost.recent) == 0 {
			continue
		}
		last := ost.recent[len(ost.recent)-1]
		if last.Verdict == runlog.VerdictOnTrack && (last.Kind == KindIdle || last.Kind == KindScope) && last.Time.After(obs.LastActivity) {
			return accountWorks
		}
	}
	return ""
}

// retry tells a worker whose tool stopped on an error to continue. A retry is
// not a nudge: the retries have a count of their own. Once the wait has
// outlasted the prompt cache, the context is cleared, as for any other cold
// message: re-reading it costs more than recovering the work from the branch
// and the issue.
func (s *Supervisor) retry(w config.Worker, st *workerState, obs Observation, now time.Time, why string) error {
	message := st.retryMessage
	cold := now.Sub(obs.LastActivity) > s.Settings.CacheTTLOrDefault()
	if cold && s.Settings.ClearWhenCold() {
		if err := s.command(w, s.Settings.ClearCommandOrDefault()); err != nil {
			return err
		}
		message = reorient + message
	}
	if err := s.Terminal.Send(w.Name, message); err != nil {
		return err
	}
	c := runlog.Checkin{Time: now, Worker: w.Name, Kind: KindRetry, Verdict: runlog.VerdictNudge, Message: message, Sent: true, Cold: cold,
		Reason: fmt.Sprintf("retry %d of %d: %s", st.retries+1, len(retryBackoff), why), Activity: obs.LastActivity, Queue: st.queueSeen}
	st.retries++
	st.retryAt, st.lastReview = time.Time{}, now
	s.record(st, c)
	return nil
}

// pendingTask returns the one-off task to hand this worker now. A worker
// takes one task at a time. A task is new work, so a busy machine holds it
// like a hand-over, and for no longer.
func (s *Supervisor) pendingTask(ctx context.Context, w config.Worker, st *workerState, now time.Time) (runlog.Task, bool) {
	if st.task != "" {
		return runlog.Task{}, false
	}
	task, ok := runlog.PendingTask(s.StateDir, w.Name)
	if !ok {
		return runlog.Task{}, false
	}
	if s.busy(ctx) != "" && now.Sub(task.Queued) < s.Machine.Capacity.MaxWaitOrDefault() {
		return runlog.Task{}, false
	}
	return task, true
}

// deliverTask hands a worker a one-off task: its brief goes into the
// worker's directory and one line tells the worker to read it.
func (s *Supervisor) deliverTask(w config.Worker, st *workerState, obs Observation, now time.Time, task runlog.Task) error {
	dir := filepath.Join(expandHome(w.Dir), TaskDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("worker %s: task %s: %w", w.Name, task.ID, err)
	}
	if err := os.WriteFile(filepath.Join(dir, task.ID+".md"), []byte(task.Brief), 0o644); err != nil {
		return fmt.Errorf("worker %s: task %s: %w", w.Name, task.ID, err)
	}
	c := runlog.Checkin{Time: now, Worker: w.Name, Kind: KindTask, Verdict: runlog.VerdictNudge, Task: task.ID,
		Reason: "the owner pushed a one-off task", Activity: obs.LastActivity, Queue: st.queueSeen}
	c.Cold = now.Sub(obs.LastActivity) > s.Settings.CacheTTLOrDefault()
	c.Message = fmt.Sprintf(taskOrder, TaskDir+"/"+task.ID+".md", TaskDir+"/"+task.ID+taskReport)
	// The same rule as for an issue: a context is kept only while it is warm
	// and the worker does not start each piece of work fresh.
	switch {
	case (w.FreshPerIssue && st.worked) || (c.Cold && s.Settings.ClearWhenCold()):
		if err := s.command(w, s.Settings.ClearCommandOrDefault()); err != nil {
			return err
		}
		c.Message = reorient + c.Message
	case st.briefStale:
		c.Message = briefChangedThen + c.Message
	}
	st.briefStale = false
	if err := s.Terminal.Send(w.Name, c.Message); err != nil {
		return err
	}
	// The message is sent before the task is marked taken. If marking fails
	// the task is handed over twice, which beats a task nobody was told of.
	if err := runlog.TakeTask(s.StateDir, task); err != nil {
		return err
	}
	c.Sent = true
	st.task, st.issue, st.look, st.verify, st.worked = task.ID, 0, false, false, true
	st.nudges, st.waits = []time.Time{now}, 0
	st.lastReview, st.reviewedActivity = now, obs.LastActivity
	s.record(st, c)
	return nil
}

// returnTask puts the task of a session that ended back in the worker's
// queue, so its next session takes it up again.
func (s *Supervisor) returnTask(w config.Worker, st *workerState) {
	if st.task == "" {
		return
	}
	if err := runlog.ReturnTask(s.StateDir, st.task, w.Name); err != nil {
		s.Logf("worker %s: %v", w.Name, err)
	}
	st.task = ""
}

// busy says why the machine has no room for new work, or "" when it has.
func (s *Supervisor) busy(ctx context.Context) string {
	if s.Busy == nil {
		return ""
	}
	return s.Busy(ctx)
}

// release hands over an issue that was held while the machine was busy. The
// reviewer already chose it; it is not asked again.
func (s *Supervisor) release(ctx context.Context, w config.Worker, st *workerState, obs Observation, now time.Time, reason string) error {
	held := st.held
	st.held = nil
	// A one-off task that was pushed while the issue was held comes before
	// it, as before any hand-over. The reviewer chooses again after the task.
	if task, ok := s.pendingTask(ctx, w, st, now); ok {
		return s.deliverTask(w, st, obs, now, task)
	}
	queue, err := s.queue(ctx, w)
	if err != nil {
		return err
	}
	item, inQueue := find(queue, held.verdict.Issue)
	if !inQueue {
		// It was closed, or taken, while it was held. The next tick reviews
		// the worker afresh.
		st.reviewedActivity = time.Time{}
		return nil
	}
	c := runlog.Checkin{Time: now, Worker: w.Name, Kind: KindCapacity, Verdict: runlog.VerdictNudge, Reason: reason,
		Activity: obs.LastActivity, Queue: fingerprint(queue)}
	if err := s.deliver(ctx, w, st, now, now.Sub(obs.LastActivity), KindCapacity, held.verdict, item, &c); err != nil {
		return err
	}
	st.lastReview, st.reviewedActivity = now, obs.LastActivity
	st.lastQueueCheck, st.queueSeen = now, c.Queue
	s.record(st, c)
	return nil
}

// command types a command of the worker's own program, such as its clear or
// model command, and gives it time to take effect. Its tool may leave the
// command typed and not run it; what is typed next would then land behind
// it, and Enter would send both as one message. So the input is looked at:
// a command still there is emptied and typed once more, and one that stays
// after that is a stuckInput.
func (s *Supervisor) command(w config.Worker, line string) error {
	for try := 1; ; try++ {
		if err := s.Terminal.Send(w.Name, line); err != nil {
			return err
		}
		s.Sleep(clearSettling)
		screen, err := s.Terminal.Capture(w.Name, terminalLines)
		if err != nil {
			return err
		}
		if !unsentInput(screen, line) {
			return nil
		}
		if try == 2 {
			return stuckInput{line: line}
		}
		// The input holds the command, so one C-c empties it and does not
		// reach the session.
		if err := s.Terminal.Interrupt(w.Name); err != nil {
			return err
		}
		s.Sleep(clearSettling)
	}
}

// stuckInput is a command the worker's tool left typed in its input twice.
// Nothing more can be typed into that session with any use.
type stuckInput struct {
	line string
}

func (e stuckInput) Error() string {
	return fmt.Sprintf("%q stayed typed in its input and did not run, after the input was emptied and it was typed again", e.line)
}

// contextOver returns the context the idle worker's session carries when
// it is over the fleet's recycle_context; 0 when it is not, or when the
// worker is not idle. A failure to read the ledger keeps the context.
func (s *Supervisor) contextOver(w config.Worker, st *workerState, idle time.Duration) int {
	limit := s.Settings.RecycleContext
	if limit <= 0 || idle < settle {
		return 0
	}
	n, err := runlog.LastContext(s.StateDir, w.Name, st.contextSince)
	if err != nil {
		s.Logf("worker %s: context: %v", w.Name, err)
		return 0
	}
	if n <= limit {
		return 0
	}
	return n
}

// paceEvery is how often the week's spend is read again from the ledgers.
const paceEvery = 5 * time.Minute

// readPace returns where the machine's spend stands against its share of
// the account's weekly budget, and keeps it for `shed status`. ok is false
// when the machine is in no account or the ledgers cannot be read.
func (s *Supervisor) readPace() (runlog.Pace, bool) {
	if s.Account == nil || !s.Account.Paced() {
		return runlog.Pace{}, false
	}
	now := s.Now()
	if !s.paceAt.IsZero() && now.Sub(s.paceAt) < paceEvery {
		return s.pace, true
	}
	start := s.Account.WeekStart(now)
	sum, err := runlog.Summarize(s.StateDir, start, now, s.Prices)
	if err != nil {
		s.Logf("pace: %v", err)
		return runlog.Pace{}, false
	}
	spend := 0.0
	for _, w := range sum.Workers {
		spend += w.Dollars
	}
	s.pace = runlog.NewPace(s.Account.Name, s.Account.WeeklyBudget, s.Account.Share(), spend, start, now)
	s.paceAt = now
	if err := runlog.WritePace(s.StateDir, s.pace); err != nil {
		s.Logf("pace: %v", err)
	}
	return s.pace, true
}

// applyPace holds new work while the account is ahead of its weekly pace.
// Ahead, only priority work is handed out. Far ahead, new work waits while
// hold_all_but other workers have some. Started work is never held: the
// issue in hand, rework, a ruling, stacked work and eye checks.
func (s *Supervisor) applyPace(w config.Worker, items []QueueItem, checkins []runlog.Checkin) {
	p, ok := s.readPace()
	if !ok || p.State == runlog.PaceOn {
		return
	}
	inHand := 0
	if st := s.workers[w.Name]; st != nil {
		inHand = st.issue
	}
	busy := 0
	latest := runlog.LatestCheckins(checkins)
	for _, other := range s.Machine.Workers {
		if other.Name == w.Name || other.Ask {
			continue
		}
		if runlog.IssueInHand(checkins, other.Name) != 0 && latest[other.Name].Verdict != runlog.VerdictDone {
			busy++
		}
	}
	keep := s.Account.HoldAllButOrDefault()
	numbers := fmt.Sprintf("($%.2f spent, pace line $%.2f)", p.Spend, p.Line)
	for i := range items {
		it := &items[i]
		if it.Number == inHand || it.resumes() || it.Look != "" {
			continue
		}
		switch {
		case p.State == runlog.PaceFarAhead && busy >= keep:
			it.Paced = fmt.Sprintf("the account is far ahead of its weekly pace %s; %d other worker%s work, and new work is held on all but %d",
				numbers, busy, plural(busy, " has", "s have"), keep)
		case !it.priority:
			it.Paced = fmt.Sprintf("the account is ahead of its weekly pace %s; only priority work is handed out", numbers)
		}
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// recycleRequested reports whether the owner asked for a fresh session for
// the worker, and whether they asked for it at once.
func (s *Supervisor) recycleRequested(worker string) (pending, immediately bool) {
	data, err := os.ReadFile(filepath.Join(s.StateDir, runlog.RecycleDir, worker))
	if err != nil {
		return false, false
	}
	return true, strings.TrimSpace(string(data)) == runlog.RecycleNow
}

// recycle ends the worker's session. The next tick finds no window and
// starts a new one, which reads the brief and waits for its first issue.
func (s *Supervisor) recycle(w config.Worker, st *workerState, now time.Time) error {
	if err := s.Terminal.Close(w.Name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.StateDir, runlog.RecycleDir, w.Name)); err != nil {
		return fmt.Errorf("worker %s: clear the recycle request: %w", w.Name, err)
	}
	s.ended(w, st, now, "its session was ended so that a fresh one starts")
	return nil
}

// endStuck ends a session whose input typing cannot reach, as a recycle
// does, so that a fresh one starts and its issue is handed over again. A
// session that sticks each time is held back by the limit on starts.
func (s *Supervisor) endStuck(w config.Worker, st *workerState, now time.Time, why string) error {
	if err := s.Terminal.Close(w.Name); err != nil {
		return err
	}
	s.ended(w, st, now, "its session was ended so that a fresh one starts: "+why)
	return nil
}

// ended forgets what the ended session had in hand and records the recycle.
func (s *Supervisor) ended(w config.Worker, st *workerState, now time.Time, reason string) {
	st.issue, st.look, st.model, st.limitedUntil = 0, false, "", time.Time{}
	s.returnTask(w, st)
	s.record(st, runlog.Checkin{Time: now, Worker: w.Name, Kind: KindRecycle, Verdict: runlog.VerdictRecycled, Reason: reason})
}

// resume acts on the owner's `shed resume`: the worker's usage limit is over,
// whatever its screen says. A worker that was at no limit is left as it is.
func (s *Supervisor) resume(worker string, st *workerState, now time.Time) {
	path := filepath.Join(s.StateDir, runlog.ResumeDir, worker)
	if _, err := os.Stat(path); err != nil {
		return
	}
	// The request is removed first: one that stayed would end the next hold too.
	if err := os.Remove(path); err != nil {
		s.Logf("worker %s: clear the resume request: %v", worker, err)
		return
	}
	held := !st.limitedUntil.IsZero()
	if !held && !st.reviewerLimited {
		return
	}
	st.limitOver, st.notBefore, st.lastError = ownerResumed, time.Time{}, ""
	if held {
		s.dropHold(worker, st, now, ownerResumed)
	}
}

// dropHold ends a limit hold before its time. It is written to the check-in
// log, so a restarted agent does not bring the hold back.
func (s *Supervisor) dropHold(worker string, st *workerState, now time.Time, why string) {
	st.limitedUntil, st.reviewedActivity, st.lastReview = time.Time{}, time.Time{}, now
	s.record(st, runlog.Checkin{Time: now, Worker: worker, Kind: KindLimit, Verdict: runlog.VerdictOnTrack, Reason: "its usage limit hold was dropped: " + why})
}

// limitKind says which usage limit a screen names: the one it names last,
// as that is the newest. "" when it names neither.
func limitKind(screen string) string {
	screen = strings.ToLower(screen)
	weekly := strings.LastIndex(screen, "weekly limit")
	fiveHour := max(strings.LastIndex(screen, "5-hour limit"), strings.LastIndex(screen, "session limit"))
	switch {
	case weekly < 0 && fiveHour < 0:
		return ""
	case weekly > fiveHour:
		return runlog.LimitWeekly
	default:
		return runlog.LimitFiveHour
	}
}

// isLimit reports whether a reviewer failed because it reached a usage limit.
// GitHub's API rate limit is not one: a read of the queue failed, and the
// reviewer's Claude account has nothing to do with it.
func isLimit(err error) bool {
	text := strings.ToLower(err.Error())
	if gitHubLimit(text) {
		return false
	}
	for _, phrase := range []string{"usage limit", "rate limit", "limit reached", "hit your limit", "weekly limit"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// gitHubLimit reports whether an error's text, in lower case, is GitHub's
// API rate limit, as gh reports it.
func gitHubLimit(text string) bool {
	return strings.Contains(text, "api rate limit") || strings.Contains(text, "secondary rate limit") ||
		(strings.HasPrefix(text, "gh ") && strings.Contains(text, "rate limit"))
}

// recover rebuilds a worker's state from the check-in log.
func (s *Supervisor) recover(worker string) *workerState {
	st := &workerState{}
	checkins, err := runlog.ReadCheckins(s.StateDir)
	if err != nil {
		s.Logf("worker %s: %v", worker, err)
		return st
	}
	for _, c := range checkins {
		if c.Worker != worker {
			continue
		}
		// A message that starts by saying the context was cleared empties it.
		if c.Sent && strings.HasPrefix(c.Message, reorient) {
			st.contextSince = c.Time
		}
		st.recent = append(st.recent, c)
		st.noted(c)
		st.reviewerLimited = false
		switch {
		case c.Verdict == runlog.VerdictStarted:
			st.contextSince = c.Time
			// A new session: nothing in hand, the model its command gave it.
			st.issue, st.look, st.verify, st.model, st.briefStale = 0, false, false, "", false
			st.task, st.worked = "", false
			st.nudges, st.waits = nil, 0
			st.starts = append(st.starts, c.Time)
			st.lastReview = c.Time
		case c.Verdict == runlog.VerdictRecycled:
			st.issue, st.look, st.verify, st.model, st.limitedUntil = 0, false, false, "", time.Time{}
			st.task, st.worked = "", false
		case c.Verdict == runlog.VerdictReleased:
			st.issue, st.look, st.verify, st.repo = 0, false, false, ""
		case c.Kind == KindBrief:
			st.briefStale = !c.Sent
		case c.Kind == KindHook:
			st.markSeen, st.waiting = c.Time, c.Verdict == runlog.VerdictNeedsOwner
		case c.Kind == KindWait:
			if c.Sent {
				st.waits++
			}
		case c.Kind == KindRetry:
			// A retry that was sent, or the word that the last one failed.
			if c.Sent {
				st.retries++
			}
			st.retryAt, st.lastReview = time.Time{}, c.Time
			st.reviewedActivity = c.Activity
		case c.Verdict == runlog.VerdictLimited && c.Activity.IsZero():
			// The reviewer was limited; the worker itself was not reviewed.
			st.reviewerLimited = true
		case c.Kind == KindIdle || c.Kind == KindScope || c.Kind == KindQueue || c.Kind == KindLimit || c.Kind == KindCapacity || c.Kind == KindTask:
			if c.Verdict == runlog.VerdictDone {
				st.task = ""
			}
			st.lastReview, st.lastQueueCheck = c.Time, c.Time
			st.reviewedActivity, st.queueSeen = c.Activity, c.Queue
			st.limitedUntil = time.Time{}
			if c.Verdict == runlog.VerdictLimited {
				st.limitedUntil = c.Until
			}
			st.retryAt = time.Time{}
			if c.Verdict == runlog.VerdictToolError {
				st.retryAt, st.retryMessage = c.Until, c.Message
			} else {
				st.retries = 0
			}
			if c.Verdict == runlog.VerdictHeld {
				// What was held is not in the log in full. The new agent
				// reviews the worker once more and holds or hands over.
				st.reviewedActivity = time.Time{}
			}
			if !c.Sent {
				continue
			}
			if c.Issue != 0 && (c.Issue != st.issue || c.Look != st.look || c.Verify != st.verify) {
				// A hand-over: the count starts again, as in deliver.
				st.nudges, st.waits = nil, 0
				st.issue, st.look, st.verify, st.repo = c.Issue, c.Look, c.Verify, c.Repo
				st.task, st.worked = "", true
			}
			if c.Task != "" {
				st.nudges, st.waits = nil, 0
				st.task, st.issue, st.look, st.verify, st.worked = c.Task, 0, false, false, true
			}
			st.nudges = append(st.nudges, c.Time)
			st.briefStale = false
			if c.Model != "" {
				st.model = c.Model
			}
		}
	}
	if len(st.recent) > recentKept {
		st.recent = st.recent[len(st.recent)-recentKept:]
	}
	return st
}

// queue lists the worker's open issues in the order to work them: the ones
// the owner put first, then rework and the issues whose question the owner
// answered, since finishing started work beats starting more, then the eye
// checks that are due on staging, then the goals the owner focused on, then by the
// owner's priority, then oldest first. An issue that another worker has in
// hand is not in it, and neither is one the owner moved to another worker.
// notePRsUnread logs once that a repository's pull requests cannot be read,
// and once that they can again. Its issues are handed out all the same.
func (s *Supervisor) notePRsUnread(repo string, issues []backlog.Issue) {
	if len(issues) == 0 {
		return
	}
	why := issues[0].PRsUnread
	if s.prsUnread[repo] == why {
		return
	}
	if s.prsUnread == nil {
		s.prsUnread = map[string]string{}
	}
	s.prsUnread[repo] = why
	if why == "" {
		s.Logf("%s: the pull requests can be read again", repo)
		return
	}
	s.Logf("%s: %s: %s", repo, backlog.PRsUnreadWords, why)
}

func (s *Supervisor) queue(ctx context.Context, w config.Worker) ([]QueueItem, error) {
	checkins, err := runlog.ReadCheckins(s.StateDir)
	if err != nil {
		return nil, err
	}
	taken := map[int]bool{}
	for _, other := range s.Machine.Workers {
		if other.Name != w.Name {
			taken[runlog.BuildingInHand(checkins, other.Name)] = true
		}
	}
	bumps, err := s.bumps()
	if err != nil {
		return nil, err
	}
	items := []QueueItem{}
	// own are the open issues this machine acts on: not the ones an
	// earlier machine's queue takes.
	var open, own []backlog.Issue
	defer func() { s.offerRecommendations(own, s.Now()) }()
	inHand := runlog.IssueInHand(checkins, w.Name)
	for _, src := range s.Machine.SourcesFor(w) {
		issues, err := s.Lister.List(ctx, src)
		if err != nil {
			return nil, err
		}
		s.notePRsUnread(src.Repo, issues)
		for n := range issues {
			issues[n].Verify = s.verifies(issues[n].Repo)
			issues[n].MergeHigh = s.mergesHigh(issues[n].Repo)
			issues[n].CrewLow = s.crewLow(issues[n].Repo)
		}
		open = append(open, issues...)
		for _, i := range issues {
			// A goal's brief holds the goal's shape for its crew: it is
			// read, never built.
			if backlog.IsGoalBrief(i.Title) {
				continue
			}
			first := ""
			if i.Number != inHand {
				first = s.firstQueue(i)
			}
			if first == "" {
				own = append(own, i)
			}
			to, bumped := bumps[i.Number]
			if taken[i.Number] || (to != "" && to != w.Name) {
				continue
			}
			if backlog.Finished(i, s.Signals) != 0 {
				continue
			}
			// An issue in the queue of an earlier machine too is built
			// there, unless this worker already has it in hand.
			if first != "" {
				items = append(items, QueueItem{Repo: i.Repo, Number: i.Number, Title: i.Title,
					Blocked: fmt.Sprintf("also in the queue of machine %s, which takes it; take one machine's label off", first)})
				continue
			}
			item := s.item(i, src, checkins)
			item.Bumped = bumped
			items = append(items, item)
		}
	}
	if items, err = s.withMoved(ctx, w, items, bumps, taken, checkins); err != nil {
		return nil, err
	}
	items = s.withLooks(ctx, w, items, own, checkins)
	items = s.withVerifies(ctx, w, items, own, checkins)
	items = s.withCrewReviews(ctx, w, items, open, checkins)
	s.queueMerges(ctx, own, checkins)
	s.restartStuckCI(ctx, own, checkins)
	s.closeFinished(ctx, own, checkins)
	s.unpark(ctx, own, checkins)
	// The holds and the pace come first: the reserve is offered when nothing
	// beside it can be acted on, held and paced work included. Then they
	// apply to the reserve, whose priority work the pace lets through.
	elsewhere := s.inFlightElsewhere(ctx, w)
	s.refreshFiled(ctx)
	s.refreshBreaker(ctx)
	modes, err := runlog.GoalModes(s.StateDir)
	if err != nil {
		// A goal's mode orders and holds work; the queue goes on without it.
		s.Logf("worker %s: %v", w.Name, err)
	}
	s.applyHolds(w, items, open, elsewhere, checkins)
	s.applyGoalModes(w, items, open, modes, checkins)
	crewGoals := s.crewGoals(w, open, checkins)
	roster := rosterText(w, open, elsewhere, checkins) + crewText(w, crewGoals, s.crewIssues(ctx, crewGoals))
	if _, err := writeRoster(w, roster); err != nil {
		// The roster helps a worker message the right peer; its queue
		// must not wait on it.
		s.Logf("%v", err)
	}
	s.applyPace(w, items, checkins)
	var reserve string
	var offered []backlog.Issue
	if items, offered, reserve, err = s.withBackfill(ctx, w, items, taken, checkins); err != nil {
		return nil, err
	}
	// A backfill issue is in no labeled source, so applyHolds needs it
	// beside them to hold it as it holds queued work.
	s.applyHolds(w, items, append(slices.Clone(open), offered...), elsewhere, checkins)
	s.applyGoalModes(w, items, append(slices.Clone(open), offered...), modes, checkins)
	s.applyPace(w, items, checkins)
	s.shareGoals(ctx, items, open)
	s.markProviders(ctx, items, open, crewGoals)
	sort.SliceStable(items, func(a, b int) bool {
		x, y := items[a], items[b]
		switch {
		case x.Bumped != y.Bumped:
			// The owner's own word comes before every rule.
			return x.Bumped
		case x.Backfill != y.Backfill:
			// The reserve comes after everything a person put in the queue.
			return y.Backfill
		case x.resumes() != y.resumes():
			return x.resumes()
		case (x.Look != "") != (y.Look != ""):
			// Merged work that waits for a look holds up a release.
			return x.Look != ""
		case (x.Verify != "") != (y.Verify != ""):
			// A pull request that waits for a verifier holds up the owner's
			// review.
			return x.Verify != ""
		case x.focus != y.focus:
			// The goals the owner focused on are finished before more
			// are started.
			return x.focus
		case x.provides != y.provides:
			// A slice that provides a contract goes before the slices
			// that wait to use it.
			return x.provides
		case x.rank != y.rank:
			return x.rank < y.rank
		case x.goalDone != y.goalDone:
			// Drive the goal nearest done to done.
			return x.goalDone > y.goalDone
		case x.Repo != y.Repo:
			return x.Repo < y.Repo
		}
		return x.Number < y.Number
	})
	s.keepQueue(w, items, reserve)
	return items, nil
}

// firstQueue returns the machine that takes the issue when it is in the
// queue of another machine before this one; "" when this machine takes it.
func (s *Supervisor) firstQueue(i backlog.Issue) string {
	if s.QueuesOf == nil {
		return ""
	}
	if machines := s.QueuesOf(i.Repo, i.LabelNames()); len(machines) > 1 && machines[0] != s.Machine.Name && slices.Contains(machines, s.Machine.Name) {
		return machines[0]
	}
	return ""
}

// keepQueue writes the worker's queue as this reading found it, with why
// each held item is held, for `shed status` and `shed queue`. The owner
// otherwise sees only the queue the watcher computes, which cannot know the
// machine's own state: its pace, its log of what is in hand.
func (s *Supervisor) keepQueue(w config.Worker, items []QueueItem, reserve string) {
	v := runlog.QueueView{Time: s.Now(), Worker: w.Name, Items: make([]runlog.QueueEntry, 0, len(items)), Reserve: reserve}
	for _, q := range items {
		v.Items = append(v.Items, runlog.QueueEntry{Repo: q.Repo, Number: q.Number, Title: q.Title, Kind: q.kind(), Hold: q.hold(), Backfill: q.Backfill})
	}
	if err := runlog.WriteQueue(s.StateDir, v); err != nil {
		s.Logf("worker %s: %v", w.Name, err)
	}
}

// item is the queue item of an open issue from this source.
func (s *Supervisor) item(i backlog.Issue, src config.IssueSource, checkins []runlog.Checkin) QueueItem {
	item := QueueItem{Repo: i.Repo, Number: i.Number, Title: i.Title, Waiting: backlog.Waiting(i, s.Signals),
		Model: s.Settings.Models.For(i.LabelNames()), Apply: s.Settings.Models.ApplyFor(i.LabelNames()),
		PR: backlog.HandedPR(i, s.Signals), rank: src.Rank(i.LabelNames())}
	item.priority = item.rank < len(src.Priority)
	item.Ruled = backlog.Ruled(i, s.Signals)
	// Handed back and not yet verified: nothing is left to build until a
	// verifier has looked.
	switch v := backlog.Verification(i, s.Signals); v.State {
	case backlog.VerifyPending:
		item.Blocked = fmt.Sprintf("pull request #%d waits for its checks, then for a verifier", v.PR)
		if i.OpenPRs[v.PR].NoCI {
			item.Blocked = fmt.Sprintf("pull request #%d has no CI on its head: every check was skipped or canceled, and the supervisor starts them again", v.PR)
		}
	case backlog.VerifyDue:
		item.Blocked = fmt.Sprintf("pull request #%d waits for a verifier", v.PR)
		if v.Since != "" {
			item.Blocked = fmt.Sprintf("pull request #%d had new commits since %s, the head a verifier passed: it waits for a verifier again", v.PR, v.Since)
		}
	}
	if red := backlog.HandedBackRed(i, s.Signals); red != "" {
		item.Blocked = red
	}
	for _, ask := range backlog.Asks(i, s.Signals) {
		if grace := s.signal(ask.Name).GraceOrDefault(); grace > 0 && !ask.Since.IsZero() {
			item.ParksAt = ask.Since.Add(grace)
		}
	}
	item.head = i.OpenPRs[item.PR].Head
	reason := backlog.Rework(i, s.Signals)
	if reason == "" {
		// A report that the fix was pushed is a claim: the head is the check.
		head, why, sent := runlog.LastRework(checkins, i.Number)
		reason = backlog.Unpushed(i, s.Signals, head, why, sent)
	}
	if reason != "" {
		if runlog.ReworkSpent(checkins, i.Number, s.Now()) {
			item.Waiting = append(item.Waiting, fmt.Sprintf("%s after %d tries", reason, runlog.ReworkLimit))
		} else {
			item.Rework = reason
		}
	}
	s.stack(&item, i)
	return item
}

// stack lets a worker go on with an issue whose pull request waits for the
// owner's review, when the fleet stacks and the hand-back lists what is
// still to do. Only a ready pull request is stacked on: a draft, or one that
// cannot merge, is not a base to build on.
func (s *Supervisor) stack(item *QueueItem, i backlog.Issue) {
	if !s.Settings.Stack || item.Rework != "" || item.PR == 0 {
		return
	}
	review := ""
	for _, sig := range s.Signals {
		if sig.FollowsPR {
			review = sig.Name
		}
	}
	pr, open := i.OpenPRs[item.PR]
	if !open || pr.Draft || pr.Problem != "" || !slices.Equal(item.Waiting, []string{review}) {
		return
	}
	remaining := backlog.Remaining(i, s.Signals)
	if len(remaining) == 0 {
		return
	}
	item.Waiting, item.ParksAt = nil, time.Time{}
	item.Stack, item.Remaining = fmt.Sprintf("pull request #%d waits for review", item.PR), remaining
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// withBackfill adds the issues of the worker's backfill sources when its
// queue has nothing it can act on. They are listed only then. An issue that
// waits on the owner, that another worker has in hand, or that carries a
// label that puts it in a queue of the fleet is left where it is. It returns
// the issues it offered, so that the holds of queued work apply to them.
//
// It also says what became of the reserve, for the queue the agent keeps for
// the owner: why it was not listed, or what it offered and what it left.
func (s *Supervisor) withBackfill(ctx context.Context, w config.Worker, items []QueueItem, taken map[int]bool, checkins []runlog.Checkin) ([]QueueItem, []backlog.Issue, string, error) {
	sources := s.Machine.BackfillFor(w)
	if len(sources) == 0 {
		return items, nil, "", nil
	}
	if s.Claimer == nil {
		return items, nil, "not listed: this agent cannot label an issue it takes", nil
	}
	if n := slices.IndexFunc(items, QueueItem.actionable); n >= 0 {
		return items, nil, fmt.Sprintf("not listed: #%d can be acted on", items[n].Number), nil
	}
	if runlog.BackfillSpent(checkins, w.Name, s.Now()) {
		return items, nil, fmt.Sprintf("not listed: the worker took %d issues from it in the last %s", runlog.BackfillLimit, spell(runlog.BackfillWindow)), nil
	}
	var offered []backlog.Issue
	var skipped skips
	for _, src := range sources {
		issues, err := s.Lister.List(ctx, src)
		if err != nil {
			return nil, nil, "", err
		}
		for _, i := range issues {
			_, queued := find(items, i.Number)
			label := slices.IndexFunc(i.LabelNames(), func(l string) bool { return slices.Contains(s.QueueLabels, l) })
			switch {
			case queued:
				skipped.add("already in the queue", i.Number)
				continue
			case taken[i.Number]:
				skipped.add("another worker has it", i.Number)
				continue
			case backlog.Finished(i, s.Signals) != 0:
				skipped.add("its work is merged", i.Number)
				continue
			case label >= 0:
				skipped.add(fmt.Sprintf("labeled %s, a queue of the fleet", i.LabelNames()[label]), i.Number)
				continue
			case !w.Crew && backlog.ReleasedForCrew(i):
				skipped.add("released for its goal's crew", i.Number)
				continue
			}
			item := s.item(i, src, checkins)
			if !item.Workable() {
				skipped.add(item.hold(), i.Number)
				continue
			}
			item.Backfill, item.claim = true, s.Machine.ClaimLabel(w, i.Repo)
			// A labeled backfill source is a pool: what is taken leaves it.
			item.unclaim, item.ReleasedBy = src.Label, backlog.ReleasedBy(i)
			items = append(items, item)
			offered = append(offered, i)
		}
	}
	return items, offered, fmt.Sprintf("listed: %d issue(s) offered%s", len(offered), skipped.words()), nil
}

// skips counts the issues a listing left out, by reason, with the first few
// numbers of each.
type skips struct {
	reasons []string
	numbers map[string][]int
}

func (k *skips) add(reason string, number int) {
	if k.numbers == nil {
		k.numbers = map[string][]int{}
	}
	if _, seen := k.numbers[reason]; !seen {
		k.reasons = append(k.reasons, reason)
	}
	k.numbers[reason] = append(k.numbers[reason], number)
}

// words says the skips as "; left out: 3 already in the queue (#4, #5, #9)".
func (k skips) words() string {
	if len(k.reasons) == 0 {
		return ""
	}
	parts := make([]string, len(k.reasons))
	for n, reason := range k.reasons {
		numbers := k.numbers[reason]
		shown := make([]string, 0, 3)
		for _, number := range numbers[:min(len(numbers), 3)] {
			shown = append(shown, fmt.Sprintf("#%d", number))
		}
		more := ""
		if len(numbers) > 3 {
			more = ", ..."
		}
		parts[n] = fmt.Sprintf("%d %s (%s%s)", len(numbers), reason, strings.Join(shown, ", "), more)
	}
	return "; left out: " + strings.Join(parts, "; ")
}

// bumps returns the issues the owner put first in line, each with the worker
// it was moved to; "" for none. A bump that names a worker the machine does
// not have moves nothing: the issue must not drop out of every queue.
func (s *Supervisor) bumps() (map[int]string, error) {
	bumps, err := runlog.Bumps(s.StateDir)
	if err != nil {
		return nil, err
	}
	for issue, to := range bumps {
		if s.Machine.TakesWork(to) != nil {
			bumps[issue] = ""
		}
	}
	return bumps, nil
}

// withMoved adds the issues the owner moved to this worker from the queue
// of another, and the bumped issues that are in no queue yet but in the
// machine's reserve. The other sources of the machine are listed only when
// there is such an issue. A bump whose issue is in none of the machine's
// queues and not in its reserve is over: the issue was closed, or lost its
// label.
func (s *Supervisor) withMoved(ctx context.Context, w config.Worker, items []QueueItem, bumps map[int]string, taken map[int]bool, checkins []runlog.Checkin) ([]QueueItem, error) {
	missing := map[int]bool{}
	for issue, to := range bumps {
		if _, here := find(items, issue); (to == w.Name || to == "") && !here && !taken[issue] {
			missing[issue] = true
		}
	}
	if len(missing) == 0 {
		return items, nil
	}
	own := s.Machine.SourcesFor(w)
	for _, src := range s.Machine.AllSources() {
		if slices.ContainsFunc(own, func(o config.IssueSource) bool { return o.Key() == src.Key() }) {
			continue
		}
		issues, err := s.Lister.List(ctx, src)
		if err != nil {
			return nil, err
		}
		for _, i := range issues {
			if !missing[i.Number] {
				continue
			}
			// A bump for the workers whose queue it is in stays there.
			delete(missing, i.Number)
			if bumps[i.Number] == w.Name {
				item := s.item(i, src, checkins)
				item.Bumped = true
				items = append(items, item)
			}
		}
	}
	if len(missing) > 0 {
		var err error
		if items, err = s.bumpedReserve(ctx, w, items, missing, checkins); err != nil {
			return nil, err
		}
	}
	for issue := range missing {
		if bumps[issue] != w.Name {
			// Another worker's reserve may have it.
			continue
		}
		s.Logf("worker %s: #%d is open in no queue of this machine and not in its reserve; its bump is dropped", w.Name, issue)
		if err := runlog.RemoveBump(s.StateDir, issue); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// bumpedReserve adds the bumped issues that are in the machine's reserve and
// in no queue yet, and takes them off missing. The worker claims such an
// issue when it is handed over, as it claims one from its own reserve. An
// issue with the queue label of another machine is that machine's: a bump
// here does not take it.
func (s *Supervisor) bumpedReserve(ctx context.Context, w config.Worker, items []QueueItem, missing map[int]bool, checkins []runlog.Checkin) ([]QueueItem, error) {
	for _, src := range s.Machine.ReserveSources() {
		issues, err := s.Lister.List(ctx, src)
		if err != nil {
			return nil, err
		}
		for _, i := range issues {
			if !missing[i.Number] || slices.ContainsFunc(i.LabelNames(), func(l string) bool { return slices.Contains(s.QueueLabels, l) }) {
				continue
			}
			claim := s.Machine.ClaimLabel(w, i.Repo)
			if claim == "" {
				// This worker has no queue of the repository to put it in.
				continue
			}
			delete(missing, i.Number)
			item := s.item(i, src, checkins)
			item.Bumped, item.Backfill, item.claim = true, true, claim
			item.unclaim, item.ReleasedBy = src.Label, backlog.ReleasedBy(i)
			items = append(items, item)
		}
	}
	return items, nil
}

// withLooks adds the eye checks that are due on staging to the queue of a
// worker that does them. A look replaces the issue's ordinary item. Where
// another worker on the machine could do it, the look does not go to the
// worker that built the work: a second reader catches a vague description.
func (s *Supervisor) withLooks(ctx context.Context, w config.Worker, items []QueueItem, open []backlog.Issue, checkins []runlog.Checkin) []QueueItem {
	if !w.EyeChecks || s.Looks == nil {
		return items
	}
	// A look is taken when another worker was handed it as a look. The
	// worker that built the work may still have the issue in hand.
	taken := map[int]bool{}
	for _, other := range s.Machine.Workers {
		if issue, look := runlog.InHand(checkins, other.Name); look && other.Name != w.Name {
			taken[issue] = true
		}
	}
	sources := s.Machine.SourcesFor(w)
	inQueue := func(repo string) func(config.IssueSource) bool {
		return func(src config.IssueSource) bool { return src.Repo == repo }
	}
	failure := ""
	for _, repo := range s.Repos {
		if !repo.Deployed() || !slices.ContainsFunc(sources, inQueue(repo.Name)) {
			continue
		}
		// The looks of machines that have nobody to do them are done here.
		lookSources, lookOpen := sources, open
		for _, src := range s.LookSources {
			if src.Repo != repo.Name {
				continue
			}
			issues, err := s.Lister.List(ctx, src)
			if err != nil {
				failure = err.Error()
				continue
			}
			lookSources, lookOpen = append(slices.Clone(lookSources), src), append(slices.Clone(lookOpen), issues...)
		}
		report, err := s.Looks.Read(ctx, repo, lookSources, lookOpen, s.Signals)
		if err != nil {
			// Building goes on without the looks. They stay undone, which
			// shed status shows; they are never taken as done.
			failure = err.Error()
			continue
		}
		deploying := s.stagingDeploy(ctx, repo, report)
		choice := slices.ContainsFunc(s.Machine.Workers, func(other config.Worker) bool {
			return other.Name != w.Name && other.EyeChecks && slices.ContainsFunc(s.Machine.SourcesFor(other), inQueue(repo.Name))
		})
		for _, look := range report.Looks {
			if look.State == looks.Blocked {
				s.tellBlocked(look)
			}
			if look.State != looks.Due || taken[look.Number] || deploying || (choice && runlog.Builder(checkins, look.Number) == w.Name) {
				continue
			}
			items = slices.DeleteFunc(items, func(q QueueItem) bool { return q.Repo == look.Repo && q.Number == look.Number })
			item := QueueItem{Repo: look.Repo, Number: look.Number, Title: look.Title,
				Look: fmt.Sprintf("pull request #%d is on staging", look.PR), Model: s.Settings.Models.For(nil)}
			if look.Production {
				// Too late to keep it out of production, not too late to find
				// a defect there.
				item.Look += ", and production already serves it: look after the fact, and report a failure as a defect in production"
			}
			if m := s.lookModel(ctx, look); m != "" {
				// A look runs its session on its own model, whatever the
				// rest of the fleet is told.
				item.Model, item.Apply = m, config.ModelSwitch
			}
			items = append(items, item)
		}
	}
	if failure != s.lookError {
		s.lookError = failure
		if failure != "" {
			s.Logf("eye checks cannot be read and are not handed out: %s", failure)
		}
	}
	return items
}

// tellBlocked tells the owner, once, of a look that a worker could not do.
// The worker moved on to its next item, so no check-in says it needs them.
// What was told is not kept across a restart of the agent: the owner hears
// of a look that is still blocked once more.
func (s *Supervisor) tellBlocked(look looks.Look) {
	key := fmt.Sprintf("%s#%d %d", look.Repo, look.Number, look.Since.Unix())
	if s.blockedTold[key] {
		return
	}
	if s.blockedTold == nil {
		s.blockedTold = map[string]bool{}
	}
	s.blockedTold[key] = true
	s.Logf("the eye check of %s#%d is blocked: %s", look.Repo, look.Number, look.Note)
	if s.Notify != nil {
		s.Notify("", fmt.Sprintf("%s: the eye check of %s#%d is blocked and waits for you: %s", s.Machine.Name, look.Repo, look.Number, look.Note))
	}
}

// tellStarved tells the owner, once each, that a worker has had no work for
// too long and that its queue is short. Neither stops anything, so nothing
// else would say so while the laptop is closed. What was told is not kept
// across a restart of the agent.
func (s *Supervisor) tellStarved(w config.Worker, st *workerState, queue []QueueItem, now time.Time) {
	if s.Notify == nil {
		return
	}
	workable, waiting, held := 0, 0, 0
	for _, q := range queue {
		switch {
		case q.Workable():
			workable++
		case len(q.Waiting) > 0:
			waiting++
		case q.Paced != "":
			held++
		}
	}
	paced := ""
	if held > 0 {
		paced = fmt.Sprintf(", and %d are held by the weekly pace", held)
	}
	if after := s.Settings.NoWorkAfterOrZero(); after > 0 && !st.noWorkTold && !st.doneSince.IsZero() && now.Sub(st.doneSince) >= after {
		st.noWorkTold = true
		s.Notify(w.Name, fmt.Sprintf("%s: worker %s has had no work for %s: %d issue(s) of its queue wait on you%s", s.Machine.Name, w.Name, spell(now.Sub(st.doneSince).Truncate(time.Minute)), waiting, paced))
	}
	// A queue the pace holds back is short on purpose.
	if s.Settings.LowQueue == 0 || held > 0 {
		return
	}
	key := fmt.Sprint(s.Machine.SourcesFor(w))
	low := workable < s.Settings.LowQueue
	if low && !s.lowTold[key] {
		s.Notify(w.Name, fmt.Sprintf("%s: the queue of worker %s has %d issue(s) a worker can act on, fewer than %d; %d wait on you", s.Machine.Name, w.Name, workable, s.Settings.LowQueue, waiting))
	}
	if s.lowTold == nil {
		s.lowTold = map[string]bool{}
	}
	s.lowTold[key] = low
}

// find returns the queue item with this number.
func find(queue []QueueItem, number int) (QueueItem, bool) {
	for _, q := range queue {
		if q.Number == number {
			return q, true
		}
	}
	return QueueItem{}, false
}

// fingerprint is a digest of what the queue holds for a worker to do: its
// workable items. It changes when one joins or leaves, when the owner's
// answer frees an issue, when a handed-back pull request needs a worker
// again, or when merged work reaches staging and is due a look. An issue that only waits on the owner is not in it: a label, a
// comment or a new hand-back that gives a worker nothing to do must not cost
// every resting worker a review.
func fingerprint(queue []QueueItem) string {
	h := sha256.New()
	for _, q := range queue {
		if q.Workable() {
			fmt.Fprintf(h, "%s#%d:%s:%s:%t:%s:%s:%s;", q.Repo, q.Number, q.Rework, q.Look, q.Ruled, q.Stack, q.StackOn, q.Elsewhere)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ownerReminder is how long a worker needs the owner before they are told
// again, once: the first notification may have gone unseen, and a worker at
// a permission prompt does nothing until someone answers.
const ownerReminder = 30 * time.Minute

// remind tells the owner, once, that a worker has needed them for
// ownerReminder, with what it needs: the text of a permission prompt, when
// its tool gave one.
func (s *Supervisor) remind(w config.Worker, st *workerState, now time.Time) {
	if s.Notify == nil || st.needsSince.IsZero() || st.reminded || now.Sub(st.needsSince) < ownerReminder {
		return
	}
	st.reminded = true
	c := st.needsCheckin
	s.Notify(w.Name, fmt.Sprintf("%s: worker %s still %s after %s: %s", s.Machine.Name, w.Name, needsOwner[c.Verdict], spell(now.Sub(st.needsSince).Truncate(time.Minute)), c.Reason))
}

// needsOwner maps the verdicts that need the owner to how a notification
// says them.
var needsOwner = map[string]string{
	runlog.VerdictNeedsOwner: "needs you",
	runlog.VerdictStuck:      "is stuck",
	runlog.VerdictError:      "could not be checked",
}

func (s *Supervisor) record(st *workerState, c runlog.Checkin) {
	// The owner is told when a worker starts to need them, not every time
	// the same state is seen again.
	previous := st.lastVerdict()
	if phrase, ok := needsOwner[c.Verdict]; ok && c.Verdict != previous && s.Notify != nil {
		s.Notify(c.Worker, fmt.Sprintf("%s: worker %s %s: %s", s.Machine.Name, c.Worker, phrase, c.Reason))
	}
	st.recent = append(st.recent, c)
	st.noted(c)
	if len(st.recent) > recentKept {
		st.recent = st.recent[len(st.recent)-recentKept:]
	}
	s.Logf("worker %s: %s %s: %s", c.Worker, c.Kind, c.Verdict, c.Reason)
	if err := runlog.AppendCheckin(s.StateDir, c); err != nil {
		s.Logf("worker %s: %v", c.Worker, err)
	}
}

// writeBrief writes the worker's brief into its directory and reports
// whether an earlier brief there was different.
func (s *Supervisor) writeBrief(w config.Worker) (changed bool, err error) {
	dir := expandHome(w.Dir)
	path := filepath.Join(dir, BriefFile)
	content := s.briefText(w)
	old, readErr := os.ReadFile(path)
	if readErr == nil && string(old) == content {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("worker %s: create brief directory: %w", w.Name, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return false, fmt.Errorf("worker %s: write brief: %w", w.Name, err)
	}
	excludeFromGit(dir)
	return readErr == nil, nil
}

// ShedBrief is what shed itself writes into a worker's brief, without the
// owner's brief and standing orders: what the owner's prose need not say.
func ShedBrief(cfg *config.Config, m config.Machine, w config.Worker) string {
	repos := slices.Clone(cfg.Repos)
	for n := range repos {
		repos[n].StandingOrders = ""
	}
	s := &Supervisor{Repos: repos, EyeCheckRepos: cfg.EyeCheckRepos(), Machine: m, Settings: cfg.Supervisor, Signals: cfg.Signals,
		QueueLabels: cfg.QueueLabels(), CrewRepos: cfg.CrewRepos()}
	if a, ok := cfg.AccountOf(m.Name); ok {
		s.Account = &a
	}
	w.Brief = ""
	return s.briefText(w)
}

func (s *Supervisor) briefText(w config.Worker) string {
	if w.Ask {
		return s.askBrief(w)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Brief for worker %s on %s\n\n%s\n", w.Name, s.Machine.Name, s.scope(w))
	if sources := s.Machine.SourcesFor(w); len(sources) > 0 {
		b.WriteString("\n## Queue\n\nYour queue is the open GitHub issues of:\n\n")
		for _, src := range sources {
			fmt.Fprintf(&b, "- %s", src.Repo)
			if src.Label != "" {
				fmt.Fprintf(&b, " with label `%s`", src.Label)
			}
			if src.Assignee != "" {
				fmt.Fprintf(&b, " assigned to `%s`", src.Assignee)
			}
			if src.Query != "" {
				fmt.Fprintf(&b, " that match `%s`", src.Query)
			}
			b.WriteString("\n")
		}
		s.backfillBrief(&b, w)
		b.WriteString("\nWork one issue at a time. The supervisor names your first issue and each next one; wait for it.\nStart each issue on a new branch from the current default branch.\nMark a pull request ready only after your last push has landed: wait until `gh pr view <number> --json headRefOid` shows the commit you pushed. CI that skips drafts runs on the head that is there when it turns ready.\nWhen you write your plan in the issue, end it with a line `**Paths:**` and the files and directories you expect to change, such as `**Paths:** internal/billing/, docs/billing.md`. The supervisor holds back other work on the same code while you have it.\nIf you find that the issue cannot be done before another issue is, write `Depends on #<number>` in a comment, report it in your hand-back, and stop: the issue waits until that one is closed. When an issue no longer waits for one it named, write `No longer depends on #<number>`: the latest line about a number wins.\nThe owner may put an issue first in your queue, or move one to you from another worker's queue. The supervisor says so when it hands it over. Such an issue is yours even where this brief does not cover it; the standing orders still hold.\nBefore you start an issue, check whether an open pull request or an unmerged branch already covers it (`gh pr list --search <number>`, `git fetch` and `git branch -r`). If one does and the supervisor did not send you back to that pull request, do not start it: another worker has it. Report what you found in the issue as a decision for the owner, say so here, and stop.\nWhen you finish an issue, or cannot go further on it, report in the issue, say so here, and stop.\nWhen you are sent back to an issue you already handed back, do what the message says and hand back again, even when nothing needed to change: post a new hand-back comment that names the pull request, as your first one did, and say what you changed or that nothing changed. The new hand-back is what tells the supervisor you are done with it.\n")
		s.remainingBrief(&b)
	}
	s.eyeCheckBrief(&b, w)
	s.verifyBrief(&b, w)
	peersBrief(&b, w)
	fmt.Fprintf(&b, `
## One-off tasks

The owner may push you a task of its own, outside your queue. The supervisor
then names a file under %s. Read it in full: it is the owner's own brief for
that task, it comes before your queue, and where it says so it goes beyond
this brief. The standing orders still hold. When the task is done, write a
report in the file the supervisor named: what you did, what you verified and
how, and what is left open. Then say so here and stop.
`, "`"+TaskDir+"/`")
	b.WriteString(`
## You work unattended

Nobody is at the keyboard. A supervisor reads this terminal from time to time
and may type a short message. Treat it as guidance inside this brief, not as a
new brief.

- Stay inside this brief. Work that it does not cover is out of scope: note it in the issue and leave it.
- Do not wait for an answer that nobody is there to give. The Choices section says which choices are yours and what to do with one that is not.
- Write the plan in the issue when you choose the approach, and write the progress when a step lands. A usage limit or a cleared context can end a turn before you stop. What is not in the issue, the branch or a pull request is lost.
- Run a long command in the foreground and wait for it. A command that must outlive your turn writes an exit marker when it ends, and you check for that marker with a timeout. A watcher built on ` + "`pgrep -f`" + ` matches its own command line and never ends. End every command you started before you hand back.
- When you learned something about this repository or its tools that the next worker should know, and that is not in its instructions yet, add a ` + "`**Lessons:**`" + ` part to your hand-back, one entry per lesson: what to do, and why. Do not edit the repository's instructions or any memory for it: the owner reads the lessons and decides where each one belongs.
- When nothing is left that you can act on, say so and stop. Do not invent work.
`)
	return b.String()
}

// askBrief is the brief of a worker that answers the owner's questions. It
// has the owner's scope and standing orders, and none of the rules for a
// queue: no issue, no choice and no task is ever put before it.
func (s *Supervisor) askBrief(w config.Worker) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Brief for worker %s on %s\n\n%s\n", w.Name, s.Machine.Name, strings.TrimSpace(w.Brief))
	if orders := strings.TrimSpace(s.StandingOrders); orders != "" {
		fmt.Fprintf(&b, "\n## Standing orders\n\n%s\n", orders)
	}
	if orders := s.repoOrders(w); orders != "" {
		b.WriteString(orders + "\n")
	}
	b.WriteString(`
## You answer questions

The owner reaches this session from another device and asks about the code
and the work of this machine. Nobody hands you an issue or a task. When you
have answered, wait for the next question.

- Answer from what you read: the code, the git history, the issues and the pull requests. Name the file and line, the commit or the issue that an answer rests on. Say what you did not check.
- Before you answer about recent work, run ` + "`git fetch`" + ` and read from the remote's default branch. The checkout you sit in may be old.
- Change nothing. Do not edit a file, commit, push, merge or deploy, and do not write to an issue or a pull request. When an answer calls for a change, describe it: the owner queues it for a worker.
- A reply that is meant for someone else, such as a customer, is a draft for the owner to send. Send nothing yourself.
- Other sessions on this machine are workers in the middle of their work. You may read their directories. Do not type into their sessions or change their files.
`)
	return b.String()
}

// remainingBrief tells a worker how to say that an issue takes more than
// one pull request, and, when the fleet stacks, how to go on while one of
// them waits for review.
func (s *Supervisor) remainingBrief(b *strings.Builder) {
	var review config.Signal
	for _, sig := range s.Signals {
		if sig.FollowsPR {
			review = sig
		}
	}
	if review.Remaining == "" {
		return
	}
	fmt.Fprintf(b, "When an issue takes more than one pull request, list what is still to do after `%s` in each hand-back but the last. A hand-back whose pull request merges and that lists nothing still to do is the issue's last: the issue is not handed out again.\n", review.Remaining)
	fmt.Fprintf(b, "When you find that merged work of another issue broke something, write `%s #<number>` in your comment or in the issue you open, so that issue is not closed as done.\n", backlog.RegressionPhrase)
	b.WriteString(s.filingRule(review.Remaining))
	fmt.Fprintf(b, "A step only the owner can do, such as one on production, goes after `%s` in your hand-back. A hand-back with no open pull request, nothing still to do and no question is not handed out again until someone writes on the issue: it waits on the owner.\n", backlog.OwnerActPhrase)
	if s.Settings.Stack {
		b.WriteString("While a pull request of yours waits for review and its hand-back lists what is still to do, the supervisor may send you on with the issue. Build the rest on a new branch from that pull request's branch, open the next pull request against that branch, and hand back as before.\n")
	}
}

// backfillBrief tells a worker that it may be handed an issue nobody
// prepared for it, and how to say that one is not ready to be worked.
func (s *Supervisor) backfillBrief(b *strings.Builder, w config.Worker) {
	ready, sources := s.signal(config.ReadySignal), s.Machine.BackfillFor(w)
	if len(sources) == 0 || ready.Ask == "" {
		return
	}
	var from []string
	for _, src := range sources {
		words := src.Repo
		if src.Label != "" {
			words += fmt.Sprintf(" with label `%s`", src.Label)
		}
		if src.Query != "" {
			words += fmt.Sprintf(" that match `%s`", src.Query)
		}
		from = append(from, words)
	}
	headed := ""
	if ready.HandBack != "" {
		headed = fmt.Sprintf(" headed `%s`", ready.HandBack)
	}
	fmt.Fprintf(b, `
When your queue has nothing you can act on, the supervisor hands you an issue from the backlog (the open issues of %s), and says so. Nobody prepared it for a worker. Before you build, check that it is ready: it says the goal or the root cause, and it has acceptance you can test. If it is, work it like any issue of your queue. If it is not, change nothing: post one comment%s with `+"`%s`"+` and what is missing, say so here, and stop. The owner fills it in, and you are given the next one.
`, strings.Join(from, ", and of "), headed, ready.Ask)
}

// eyeCheckBrief tells a worker that does eye checks where staging is, what
// it may do there, and what to write for a pass, a failure and a check it
// could not do.
func (s *Supervisor) eyeCheckBrief(b *strings.Builder, w config.Worker) {
	if !w.EyeChecks {
		return
	}
	eyes, decision := s.signal(config.EyesSignal), s.signal("decision")
	b.WriteString(`
## Eye checks

Some hand-overs are eye checks, and the supervisor says so. The work is
merged and staging serves it. Someone must look at it there before it goes to
production, and that is you. It is not work to build.

`)
	for _, src := range s.Machine.SourcesFor(w) {
		for _, repo := range s.Repos {
			if repo.Name != src.Repo || !repo.Deployed() {
				continue
			}
			fmt.Fprintf(b, "- %s: staging", repo.Name)
			if repo.Staging.URL != "" {
				fmt.Fprintf(b, " is %s", repo.Staging.URL)
			}
			b.WriteString(".\n")
			if orders := strings.TrimSpace(repo.Staging.Orders); orders != "" {
				orders = strings.ReplaceAll(orders, config.WorkerPlaceholder, w.Name)
				fmt.Fprintf(b, "  Orders there: %s\n", strings.ReplaceAll(orders, "\n", "\n  "))
			}
			if repo.Staging.Viewport != "" {
				fmt.Fprintf(b, "  Viewport: look at %s, unless the hand-back names another size.\n", repo.Staging.Viewport)
			}
		}
	}
	fmt.Fprintf(b, `
How to do one:

- Read the issue's last hand-back. What to look at, and what a pass looks like, is after `+"`%s`"+`.
- Look on staging, in a browser. Change no product code.
- On staging, do anything the orders above do not forbid.
- The check needs a state staging does not have (a customer, an order, a setting): make it first, by acts on staging or with the repository's tool for staging states. "Change no product code" does not cover running a staging-state scenario. When neither can make it, do not build the seed yourself: post a comment on the issue that starts with `+"`%s: %s:`"+` and names the state staging lacks. The look goes back to its builder as rework, to add the seed.
- Look at the viewport the check names. Read the size your browser really has (`+"`window.innerWidth`"+` by `+"`window.innerHeight`"+`); do not take it from what you asked for. Whatever you post, say that size in it, as in `+"`viewport 1440x900`"+`.
- You cannot get the size the check names: if what is to be judged does not depend on the size, look at the size you have. If it does, you are blocked, and your comment says the size you had and the size that was asked.
- It passes: post a comment on the issue that starts with `+"`%s:`"+` and says what you saw.
- It fails: reopen the issue (`+"`gh issue reopen`"+`) and post a comment headed `+"`%s`"+`. Write `+"`%s:`"+` with what you saw against what was expected (the screen and the viewport). Then, for each failure, decide the fix by the owner's defaults and record it after `+"`%s`"+`. Then write `+"`%s`"+` as `+"`none`"+`, unless a fix touches this ground: %s. That one is the question for the owner, with your recommendation. A failed look goes back to a worker as rework. Do not fix it yourself in this session.
- You could not do it (staging is down, the description is too vague to judge, the check needs an act the orders forbid): you are blocked. Data you can make and a sign-in are not reasons to stop: make the data, and sign in as the orders say or with a user you make. Post a comment on the issue that starts with `+"`%s:`"+` and says, on that line, what stopped you and what the owner must do about it. Post nothing that says checked or failed. Then say so here and stop: the check is the owner's to clear, and the supervisor gives you your next item. A check you could not do has not passed.
`, eyes.Ask, eyes.BlockedBy, backlog.NoDataNote, eyes.AnsweredBy, eyes.HandBack, eyes.FailedBy, decision.Decided, decision.Ask, decision.Risky, eyes.BlockedBy)
}

// lookModel is the model a look runs on: the one its pull request's risk
// tier names, else the eye-check model. Empty leaves the issue's own.
func (s *Supervisor) lookModel(ctx context.Context, look looks.Look) string {
	models := s.Settings.Models
	if len(models.EyeChecksByTier) > 0 && s.Diffs != nil {
		tier, _, err := s.tierOf(ctx, look.Repo, look.PR)
		if err != nil {
			// The tier only picks the model: the look goes on without it.
			s.Logf("eye check of %s#%d: tier of pull request #%d: %v", look.Repo, look.Number, look.PR, err)
		} else if m := models.EyeChecksByTier[tier]; m != "" {
			return m
		}
	}
	return models.EyeChecks
}

// signal returns the signal with this name.
func (s *Supervisor) signal(name string) config.Signal {
	for _, sig := range s.Signals {
		if sig.Name == name {
			return sig
		}
	}
	return config.Signal{}
}

// filingRule tells a worker when a new issue is worth opening. Splitting
// ends the worker's issue now and leaves the cost to the chain it makes:
// each link a full pull request, checks and merge.
func (s *Supervisor) filingRule(remaining string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Do small work next to your issue in the same pull request, or list it after `%s` on the same issue. The rest of your own issue's scope is never a new issue. Open a new issue only for a large discovery or follow-up that is truly separate from your issue's goal, and start its body with `%s #<your issue>`.", remaining, backlog.FoundWhilePhrase)
	var quotas []string
	for _, r := range s.Repos {
		if r.IssueQuota > 0 {
			quotas = append(quotas, fmt.Sprintf("%d a day in %s", r.IssueQuota, r.Name))
		}
	}
	if len(quotas) > 0 {
		fmt.Fprintf(&b, " Workers may open %s, all workers together; past that an issue waits for the owner. Do not spend the quota on what fits in your issue.", strings.Join(quotas, ", "))
	}
	b.WriteString(" When your issue is too big for one pull request, do not split it: hand back with `Not ready: too big:` and the slices you see, and the owner shapes it.\n")
	return b.String()
}

// scope is what the worker must stay inside: its brief, the owner's standing
// orders, and which choices are its own to make. The worker reads it and the
// reviewer judges against it.
func (s *Supervisor) scope(w config.Worker) string {
	scope := strings.TrimSpace(w.Brief)
	if orders := strings.TrimSpace(s.StandingOrders); orders != "" {
		scope += "\n\n## Standing orders\n\n" + orders
	}
	return scope + s.repoOrders(w) + s.choices()
}

// repoOrders are the standing orders of each repository the worker's queue
// takes issues from, each under its own heading, in the order of its
// sources. A worker reads only its own repositories' rules.
func (s *Supervisor) repoOrders(w config.Worker) string {
	var b strings.Builder
	var seen []string
	for _, src := range s.Machine.SourcesFor(w) {
		if slices.Contains(seen, src.Repo) {
			continue
		}
		seen = append(seen, src.Repo)
		for _, r := range s.Repos {
			if orders := strings.TrimSpace(r.StandingOrders); r.Name == src.Repo && orders != "" {
				fmt.Fprintf(&b, "\n\n## Standing orders for %s\n\n%s", r.Name, orders)
			}
		}
	}
	return b.String()
}

// choices tells a worker which choices to make by itself and which to ask
// the owner. Nobody answers while it works, so only a risky choice stops an
// issue, and it stops that issue alone.
func (s *Supervisor) choices() string {
	d := s.signal(config.DecisionSignal)
	if d.Ask == "" {
		return ""
	}
	where := fmt.Sprintf("after the words `%s`", d.Ask)
	if d.HandBack != "" {
		where += fmt.Sprintf(", in a comment headed `%s`", d.HandBack)
	}
	return fmt.Sprintf(`

## Choices

Nobody answers while you work. A choice is one of two kinds.

- Risky: %s. Do not make such a choice. Write the question and your recommendation in an issue comment %s. The owner has %s to answer. Until then go on with the parts of the issue that the question does not touch; when none is left, say so here and stop. After that time the issue is parked and the supervisor gives you the next one. The owner's answer brings it back, ahead of new work.
- Safe: every other choice. Take the conservative option, the one that is easy to reverse, and go on. Do not stop and do not ask. Record it in your hand-back after the words `+"`%s`"+`: what you chose, the alternative, and how to reverse it. The owner reads these and may overrule one; the issue then comes back to a worker.`, strings.TrimSpace(d.Risky), where, spell(d.GraceOrDefault()), d.Decided)
}

// excludeFromGit keeps the brief out of the worker's commits. It is best
// effort: the directory may not be a git repository.
func excludeFromGit(dir string) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return
	}
	gitDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	exclude := filepath.Join(gitDir, "info", "exclude")
	if data, _ := os.ReadFile(exclude); strings.Contains(string(data), ".shed/") {
		return
	}
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		return
	}
	if f, err := os.OpenFile(exclude, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.WriteString("\n.shed/\n")
		f.Close()
	}
}

func expandHome(dir string) string {
	if rest, ok := strings.CutPrefix(dir, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return dir
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// spell writes a whole number of hours or minutes as a person would: 15m,
// not 15m0s.
func spell(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

// within keeps the times inside loopWindow of now.
func within(times []time.Time, now time.Time) []time.Time {
	kept := times[:0]
	for _, t := range times {
		if now.Sub(t) < loopWindow {
			kept = append(kept, t)
		}
	}
	return kept
}

// envPrefix sets the worker's own variables on its session's command line,
// in name order.
func envPrefix(env map[string]string) string {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name + "=" + shellQuote(env[name]) + " ")
	}
	return b.String()
}

// recordContext writes how many tokens the worker's tool loads before its
// first item, for shed status. A failure costs only the number.
func (s *Supervisor) recordContext(w config.Worker) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	total := 0
	for _, src := range sources.Collect(expandHome(w.Dir), home) {
		total += src.Tokens
	}
	if err := runlog.WriteContext(s.StateDir, w.Name, total); err != nil {
		s.Logf("worker %s: %v", w.Name, err)
	}
}
