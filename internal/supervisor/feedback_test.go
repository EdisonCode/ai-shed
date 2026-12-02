package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/edisoncode/ai-shed/internal/config"
	"github.com/edisoncode/ai-shed/internal/runlog"
)

func TestAFeedbackDraftPromptIsReportedOnceWithItsFixAndNoKeyIsPressed(t *testing.T) {
	f := started(t, config.Supervisor{}, onTrack)
	f.term.screen = inputBox("", "> ") + "\n  How is Claude doing this session?\n  1 to review · 2 to send · 0 to dismiss\n"
	f.tick(2 * time.Minute)
	c := f.lastCheckin(t)
	if c.Verdict != runlog.VerdictNeedsOwner || !strings.Contains(c.Reason, "press 0") || !strings.Contains(c.Reason, "sends nothing") {
		t.Fatalf("check-in = %+v, want an owner item that says to press 0", c)
	}
	n := len(f.checkins(t))
	f.tick(2 * time.Minute)
	if got := len(f.checkins(t)); got != n {
		t.Fatalf("the prompt was reported again: %d check-ins, want %d", got, n)
	}
	if len(f.term.sent) != 0 || len(f.reviewer.prompts) != 0 {
		t.Fatalf("sent %v and asked the reviewer %d times; want neither", f.term.sent, len(f.reviewer.prompts))
	}
}
