package serve

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
)

// event is what a test compares of a queued event.
type event struct{ kind, state, key, summary string }

func eventsOf(entries []eventEntry) []event {
	var out []event
	for _, e := range entries {
		out = append(out, event{e.Kind, e.State, e.Key, e.Summary})
	}
	return out
}

const (
	conflictedKind = contracts.EventChangeConflicted
	outOfDateKind  = contracts.EventChangeOutOfDate
	checksKind     = contracts.EventChangeChecksFailed
	baseKind       = contracts.EventChangeBaseFailed
	acceptedKind   = contracts.EventChangeAccepted
	closedKind     = contracts.EventChangeClosed
	handedKind     = contracts.EventChangeHandedOver
	runningKind    = contracts.EventChangeChecksRunning
	passedKind     = contracts.EventChangeChecksPassed
	open           = contracts.EventOpen
	cleared        = contracts.EventCleared
)

// keysOf is key as a set of open keys: none when key is empty.
func keysOf(key string) []string {
	if key == "" {
		return nil
	}
	return []string{key}
}

func ptr[T any](v T) *T { return &v }

// The commits of the tests: the head of the pull request, a newer head, the base's
// tip, and a newer tip.
var (
	head1, head2 = sha(1), sha(2)
	tip1, tip2   = sha(11), sha(12)
	merge1       = sha(21)
)

// pullAt is an open draft pull request at headSHA: a draft sends no change.handed_over.
func pullAt(headSHA string, mergeable *bool) *github.PullRead {
	return &github.PullRead{Number: 7, State: "open", Draft: true, Mergeable: mergeable, HeadSHA: headSHA, HeadRef: testBranch, BaseRef: "main"}
}

// readyAt is an open pull request at headSHA that is ready for review.
func readyAt(headSHA string) *github.PullRead {
	p := pullAt(headSHA, nil)
	p.Draft = false
	return p
}

// closedAt is a pull request at headSHA closed without a merge, or merged with the
// merge commit mergeSHA when it is set.
func closedAt(headSHA, mergeSHA string) *github.PullRead {
	return &github.PullRead{Number: 7, State: "closed", Merged: mergeSHA != "", MergeCommitSHA: mergeSHA, HeadSHA: headSHA, HeadRef: testBranch, BaseRef: "main"}
}

// runningChecks is the checks of a commit with one still running, beside failed when
// a name is given.
func runningChecks(failed ...string) *github.ChecksRead {
	c := &github.ChecksRead{State: github.ChecksPending, Running: true, StatusesRead: true}
	if len(failed) > 0 {
		c.State, c.Failed = github.ChecksFailed, failedChecks(failed...).Failed
	}
	return c
}

// failedChecks is the checks of a commit where those of names failed, each a job of
// GitHub Actions whose id is 500 and its place in names.
func failedChecks(names ...string) *github.ChecksRead {
	c := &github.ChecksRead{State: github.ChecksFailed, StatusesRead: true}
	for i, name := range names {
		c.Failed = append(c.Failed, github.FailedCheck{Name: name, ID: int64(500 + i), App: "github-actions"})
	}
	return c
}

func checksIn(state string) *github.ChecksRead {
	return &github.ChecksRead{State: state, StatusesRead: true}
}

// passedChecks is the checks of a commit that all ended and did not fail: each of names
// passed, or has no result when it ends in "?".
func passedChecks(names ...string) *github.ChecksRead {
	c := checksIn(github.ChecksPassed)
	for _, name := range names {
		check := contracts.EventCheck{Name: name, State: contracts.EventCheckPassed}
		if n, ok := strings.CutSuffix(name, "?"); ok {
			check = contracts.EventCheck{Name: n, State: contracts.EventCheckNoResult}
		}
		c.Ended = append(c.Ended, check)
	}
	return c
}

// withoutStatuses is c read by a token that reads no commit statuses.
func withoutStatuses(c *github.ChecksRead) *github.ChecksRead {
	c.StatusesRead = false
	return c
}

// TestTheTransitionsOfAPullRequest runs each condition of a pull request, and its merge,
// close, reopen and drafts, from a record,
// with the head head1 and the base's tip tip1 unless a case says else, and the reads,
// and checks the events queued and that what Qory Apiary took as open is unchanged.
func TestTheTransitionsOfAPullRequest(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	k11 := head1 + "/" + tip1
	for _, tc := range []struct {
		name string
		open map[string]string
		tip  string
		r    pullReads
		want []event
	}{
		{name: "conflicted holds", r: pullReads{Pull: pullAt(head1, ptr(false))},
			want: []event{{conflictedKind, open, k11, "The pull request has merge conflicts with main."}}},
		{name: "conflicted with the same key", open: map[string]string{conflictedKind: k11}, r: pullReads{Pull: pullAt(head1, ptr(false))}},
		{name: "conflicted at a new head", open: map[string]string{conflictedKind: k11}, r: pullReads{Pull: pullAt(head2, ptr(false))},
			want: []event{
				{conflictedKind, cleared, k11, "The pull request has new commits."},
				{conflictedKind, open, head2 + "/" + tip1, "The pull request has merge conflicts with main."},
			}},
		{name: "conflicted at a new tip", open: map[string]string{conflictedKind: k11}, tip: tip2, r: pullReads{Pull: pullAt(head1, ptr(false))},
			want: []event{
				{conflictedKind, cleared, k11, "The branch main has new commits."},
				{conflictedKind, open, head1 + "/" + tip2, "The pull request has merge conflicts with main."},
			}},
		{name: "conflicted ended", open: map[string]string{conflictedKind: k11}, r: pullReads{Pull: pullAt(head1, ptr(true))},
			want: []event{{conflictedKind, cleared, k11, "The pull request no longer has merge conflicts with main."}}},
		{name: "conflicted ended, never open", r: pullReads{Pull: pullAt(head1, ptr(true))}},
		{name: "mergeable null at a new head", open: map[string]string{conflictedKind: k11}, r: pullReads{Pull: pullAt(head2, nil)}},
		{name: "conflicted with no tip read", tip: "-", r: pullReads{Pull: pullAt(head1, ptr(false))}},

		{name: "out of date holds", r: pullReads{Behind: ptr(3)},
			want: []event{{outOfDateKind, open, k11, "The pull request is 3 commits behind main."}}},
		{name: "out of date by one commit", r: pullReads{Behind: ptr(1)},
			want: []event{{outOfDateKind, open, k11, "The pull request is 1 commit behind main."}}},
		{name: "out of date with the same key", open: map[string]string{outOfDateKind: k11}, r: pullReads{Behind: ptr(4)}},
		{name: "out of date at a new head", open: map[string]string{outOfDateKind: k11}, r: pullReads{Pull: pullAt(head2, nil), Behind: ptr(2)},
			want: []event{
				{outOfDateKind, cleared, k11, "The pull request has new commits."},
				{outOfDateKind, open, head2 + "/" + tip1, "The pull request is 2 commits behind main."},
			}},
		{name: "out of date at a new tip", tip: tip2, open: map[string]string{outOfDateKind: k11}, r: pullReads{Behind: ptr(2)},
			want: []event{
				{outOfDateKind, cleared, k11, "The branch main has new commits."},
				{outOfDateKind, open, head1 + "/" + tip2, "The pull request is 2 commits behind main."},
			}},
		{name: "out of date ended", open: map[string]string{outOfDateKind: k11}, r: pullReads{Behind: ptr(0)},
			want: []event{{outOfDateKind, cleared, k11, "The pull request is up to date with main."}}},
		{name: "up to date, never behind", r: pullReads{Behind: ptr(0)}},
		{name: "out of date, behind not read", open: map[string]string{outOfDateKind: k11}, r: pullReads{Pull: pullAt(head1, nil)}},
		{name: "out of date with no tip read", tip: "-", r: pullReads{Behind: ptr(3)}},

		{name: "checks failed", r: pullReads{Checks: failedChecks("build", "lint")},
			want: []event{{checksKind, open, head1, "2 checks failed on the pull request: build, lint."}}},
		{name: "one check failed", r: pullReads{Checks: failedChecks("build")},
			want: []event{{checksKind, open, head1, "1 check failed on the pull request: build."}}},
		{name: "checks failed with the same key", open: map[string]string{checksKind: head1}, r: pullReads{Checks: failedChecks("build")}},
		{name: "checks failed at a new head", open: map[string]string{checksKind: head1}, r: pullReads{Pull: pullAt(head2, nil), Checks: failedChecks("lint")},
			want: []event{
				{checksKind, cleared, head1, "The pull request has new commits."},
				{checksKind, open, head2, "1 check failed on the pull request: lint."},
			}},
		{name: "checks pass", open: map[string]string{checksKind: head1}, r: pullReads{Checks: checksIn(github.ChecksPassed)},
			want: []event{{checksKind, cleared, head1, "The checks on the pull request pass."}}},
		{name: "checks pass, never failed", r: pullReads{Checks: checksIn(github.ChecksPassed)}},
		{name: "checks pending", open: map[string]string{checksKind: head1}, r: pullReads{Checks: checksIn(github.ChecksPending)}},
		{name: "no checks", open: map[string]string{checksKind: head1}, r: pullReads{Checks: checksIn(github.ChecksNone)}},
		{name: "a new head, checks pending", open: map[string]string{checksKind: head1}, r: pullReads{Pull: pullAt(head2, nil), Checks: checksIn(github.ChecksPending)},
			want: []event{{checksKind, cleared, head1, "The pull request has new commits."}}},
		{name: "a new head, checks not read", open: map[string]string{checksKind: head1}, r: pullReads{Pull: pullAt(head2, nil)},
			want: []event{{checksKind, cleared, head1, "The pull request has new commits."}}},

		{name: "merged", open: map[string]string{conflictedKind: k11, outOfDateKind: k11, checksKind: head1},
			r: pullReads{Pull: &github.PullRead{Number: 7, State: "closed", Merged: true, HeadSHA: head1, BaseRef: "main"}, Checks: failedChecks("build"), Behind: ptr(3)},
			want: []event{
				{conflictedKind, cleared, k11, "The pull request was merged."},
				{outOfDateKind, cleared, k11, "The pull request was merged."},
				{checksKind, cleared, head1, "The pull request was merged."},
			}},
		{name: "closed", open: map[string]string{checksKind: head1},
			r:    pullReads{Pull: &github.PullRead{Number: 7, State: "closed", HeadSHA: head1, BaseRef: "main"}},
			want: []event{{checksKind, cleared, head1, "The pull request was closed."}, {closedKind, open, head1, "The pull request was closed."}}},
		{name: "closed, nothing open", r: pullReads{Pull: &github.PullRead{Number: 7, State: "closed", Merged: true, HeadSHA: head1, BaseRef: "main"}}},

		{name: "merged sends the merge commit", r: pullReads{Pull: closedAt(head1, merge1)},
			want: []event{{acceptedKind, open, merge1, "The pull request was merged."}}},
		{name: "merged, the merge taken", open: map[string]string{acceptedKind: merge1}, r: pullReads{Pull: closedAt(head1, merge1)}},
		{name: "merged while closed is open", open: map[string]string{closedKind: head1, runningKind: head1}, r: pullReads{Pull: closedAt(head2, merge1)},
			want: []event{
				{runningKind, cleared, head1, "The pull request was merged."},
				{closedKind, cleared, head1, "The pull request was merged."},
				{acceptedKind, open, merge1, "The pull request was merged."},
			}},
		{name: "closed at its head", r: pullReads{Pull: closedAt(head2, "")},
			want: []event{{closedKind, open, head2, "The pull request was closed."}}},
		{name: "closed, the close taken", open: map[string]string{closedKind: head1}, r: pullReads{Pull: closedAt(head2, "")}},
		{name: "reopened", open: map[string]string{closedKind: head1}, r: pullReads{Pull: pullAt(head1, nil)},
			want: []event{{closedKind, cleared, head1, "The pull request was reopened."}}},
		{name: "reopened, checks read alone", open: map[string]string{closedKind: head1}, r: pullReads{Checks: checksIn(github.ChecksPassed)}},

		{name: "ready for review", r: pullReads{Pull: readyAt(head1)},
			want: []event{{handedKind, open, head1, "The pull request is ready for review."}}},
		{name: "ready, new commits keep the key", open: map[string]string{handedKind: head1}, r: pullReads{Pull: readyAt(head2)}},
		{name: "converted to a draft", open: map[string]string{handedKind: head1}, r: pullReads{Pull: pullAt(head2, nil)},
			want: []event{{handedKind, cleared, head1, "The pull request was converted to a draft."}}},
		{name: "a draft, never ready", r: pullReads{Pull: pullAt(head1, nil)}},
		{name: "ready, not read", r: pullReads{Checks: checksIn(github.ChecksPassed)}},

		{name: "checks running", r: pullReads{Checks: runningChecks()},
			want: []event{{runningKind, open, head1, "Checks are running on the pull request."}}},
		{name: "checks running beside a failure", r: pullReads{Checks: runningChecks("build")},
			want: []event{
				{checksKind, open, head1, "1 check failed on the pull request: build."},
				{runningKind, open, head1, "Checks are running on the pull request."},
			}},
		{name: "checks running with the same key", open: map[string]string{runningKind: head1}, r: pullReads{Checks: runningChecks()}},
		{name: "checks finished", open: map[string]string{runningKind: head1}, r: pullReads{Checks: checksIn(github.ChecksPassed)},
			want: []event{{runningKind, cleared, head1, "The checks on the pull request finished."}}},
		{name: "checks finished with a failure", open: map[string]string{runningKind: head1}, r: pullReads{Checks: failedChecks("lint")},
			want: []event{
				{runningKind, cleared, head1, "The checks on the pull request finished."},
				{checksKind, open, head1, "1 check failed on the pull request: lint."},
			}},
		{name: "a new head, every cleared event first", open: map[string]string{checksKind: head1, runningKind: head1}, r: pullReads{Pull: pullAt(head2, nil), Checks: runningChecks("lint")},
			want: []event{
				{checksKind, cleared, head1, "The pull request has new commits."},
				{runningKind, cleared, head1, "The pull request has new commits."},
				{checksKind, open, head2, "1 check failed on the pull request: lint."},
				{runningKind, open, head2, "Checks are running on the pull request."},
			}},
		{name: "checks running at a new head", open: map[string]string{runningKind: head1}, r: pullReads{Pull: pullAt(head2, nil), Checks: runningChecks()},
			want: []event{
				{runningKind, cleared, head1, "The pull request has new commits."},
				{runningKind, open, head2, "Checks are running on the pull request."},
			}},
		{name: "a new head, running not read", open: map[string]string{runningKind: head1}, r: pullReads{Pull: pullAt(head2, nil)},
			want: []event{{runningKind, cleared, head1, "The pull request has new commits."}}},

		{name: "every check ended", r: pullReads{Checks: passedChecks("build", "deploy?")},
			want: []event{{passedKind, open, head1, "The checks on the pull request ended, and none failed."}}},
		{name: "every check ended, statuses not read", r: pullReads{Checks: withoutStatuses(passedChecks("build"))}},
		{name: "every check ended, none with a visible name", r: pullReads{Checks: passedChecks("\u200b")}},
		{name: "an ended check beside a running one", r: pullReads{Checks: &github.ChecksRead{State: github.ChecksPending, Running: true, StatusesRead: true, Ended: passedChecks("build").Ended}},
			want: []event{{runningKind, open, head1, "Checks are running on the pull request."}}},
		{name: "an ended check beside a failed one", r: pullReads{Checks: &github.ChecksRead{State: github.ChecksFailed, Failed: failedChecks("lint").Failed, StatusesRead: true, Ended: passedChecks("build").Ended}},
			want: []event{{checksKind, open, head1, "1 check failed on the pull request: lint."}}},
		{name: "1000 checks", r: pullReads{Checks: passedChecks(slices.Repeat([]string{"build"}, 1000)...)},
			want: []event{{passedKind, open, head1, "The checks on the pull request ended, and none failed."}}},
		{name: "a passed check runs again", open: map[string]string{passedKind: head1}, r: pullReads{Checks: runningChecks()},
			want: []event{
				{passedKind, cleared, head1, "Checks are running on the pull request."},
				{runningKind, open, head1, "Checks are running on the pull request."},
			}},
		{name: "a passed check fails", open: map[string]string{passedKind: head1}, r: pullReads{Checks: failedChecks("build")},
			want: []event{
				{passedKind, cleared, head1, "1 check failed on the pull request: build."},
				{checksKind, open, head1, "1 check failed on the pull request: build."},
			}},
		{name: "passed, then statuses not read", open: map[string]string{passedKind: head1}, r: pullReads{Checks: withoutStatuses(passedChecks("build"))},
			want: []event{{passedKind, cleared, head1, "Not all checks on the pull request can be listed."}}},
		{name: "passed, then 1001 checks", open: map[string]string{passedKind: head1}, r: pullReads{Checks: passedChecks(slices.Repeat([]string{"build"}, 1001)...)},
			want: []event{{passedKind, cleared, head1, "Not all checks on the pull request can be listed."}}},
		{name: "passed, then a list of 1 MiB", open: map[string]string{passedKind: head1}, r: pullReads{Checks: passedChecks(slices.Repeat([]string{strings.Repeat("🙂", 300)}, 1000)...)},
			want: []event{{passedKind, cleared, head1, "Not all checks on the pull request can be listed."}}},
		{name: "passed, a new head, checks not read", open: map[string]string{passedKind: head1}, r: pullReads{Pull: pullAt(head2, nil)},
			want: []event{{passedKind, cleared, head1, "The pull request has new commits."}}},
		{name: "passed, then merged", open: map[string]string{passedKind: head1}, r: pullReads{Pull: closedAt(head1, merge1)},
			want: []event{{passedKind, cleared, head1, "The pull request was merged."}, {acceptedKind, open, merge1, "The pull request was merged."}}},
		{name: "a new head, all three kinds open", open: map[string]string{checksKind: head1, runningKind: head1, passedKind: head1}, r: pullReads{Pull: pullAt(head2, nil), Checks: passedChecks("build")},
			want: []event{
				{checksKind, cleared, head1, "The pull request has new commits."},
				{runningKind, cleared, head1, "The pull request has new commits."},
				{passedKind, cleared, head1, "The pull request has new commits."},
				{passedKind, open, head2, "The checks on the pull request ended, and none failed."},
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &watchedDraft{ChangeRequestID: testChangeID, BaseBranch: "main", HeadSHA: head1, Open: map[string][]string{}}
			for k, v := range tc.open {
				d.Open[k] = []string{v}
			}
			if key := tc.open[checksKind]; key != "" {
				d.Listed = listedChecks{Key: key, Names: []string{"build"}}
			}
			b := &watchedBase{Tip: tip1}
			switch tc.tip {
			case "-":
				b.Tip = ""
			case "":
			default:
				b.Tip = tc.tip
			}
			got := pullEvents(octoApp, 7, d, b, tc.r, nil, now)
			if !reflect.DeepEqual(eventsOf(got), tc.want) {
				t.Errorf("events\n got %v\nwant %v", eventsOf(got), tc.want)
			}
			for _, e := range got {
				if e.Repository != octoApp || e.Number != 7 || e.Base != "" || e.Comment != nil {
					t.Errorf("the event's subject: %+v", e)
				}
			}
			want := map[string][]string{}
			for k, v := range tc.open {
				want[k] = []string{v}
			}
			if !reflect.DeepEqual(d.Open, want) {
				t.Errorf("open changed to %v", d.Open)
			}
			if tc.r.Pull != nil && d.HeadSHA != tc.r.Pull.HeadSHA {
				t.Errorf("head %s", d.HeadSHA)
			}
			if closed := tc.r.Pull != nil && tc.r.Pull.State == "closed"; closed != !d.ClosedAt.IsZero() {
				t.Errorf("closed_at %v", d.ClosedAt)
			}
		})
	}
}

// TestAClosedPullRequestSendsNothingMore reads a pull request closed earlier: a read
// that does not say it is open again sends nothing; one that does watches it again.
func TestAClosedPullRequestSendsNothingMore(t *testing.T) {
	closedAt := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	d := &watchedDraft{BaseBranch: "main", HeadSHA: head1, ClosedAt: closedAt}
	b := &watchedBase{Tip: tip1}
	if got := pullEvents(octoApp, 7, d, b, pullReads{Checks: failedChecks("build")}, nil, time.Now()); len(got) != 0 || !d.ClosedAt.Equal(closedAt) {
		t.Errorf("closed: %v, closed_at %v", eventsOf(got), d.ClosedAt)
	}
	got := pullEvents(octoApp, 7, d, b, pullReads{Pull: pullAt(head1, ptr(false))}, nil, time.Now())
	if !reflect.DeepEqual(eventsOf(got), []event{{conflictedKind, open, head1 + "/" + tip1, "The pull request has merge conflicts with main."}}) || !d.ClosedAt.IsZero() {
		t.Errorf("reopened: %v, closed_at %v", eventsOf(got), d.ClosedAt)
	}
}

// TestTheTransitionsOfABase runs change.base_failed: a failing tip opens, the same key
// sends nothing, and a passing tip clears.
func TestTheTransitionsOfABase(t *testing.T) {
	for _, tc := range []struct {
		name string
		open string
		r    baseReads
		want []event
	}{
		{name: "fails", r: baseReads{Tip: tip1, Checks: failedChecks("build")}, want: []event{{baseKind, open, tip1, "Checks fail on main at " + tip1[:7] + "."}}},
		{name: "fails with the same key", open: tip1, r: baseReads{Tip: tip1, Checks: failedChecks("build")}},
		{name: "passes", open: tip1, r: baseReads{Checks: checksIn(github.ChecksPassed)}, want: []event{{baseKind, cleared, tip1, "Checks pass on main."}}},
		{name: "passes, never failed", r: baseReads{Checks: checksIn(github.ChecksPassed)}},
		{name: "a new tip fails", open: tip1, r: baseReads{Tip: tip2, Checks: failedChecks("build")},
			want: []event{{baseKind, cleared, tip1, "The branch main has new commits."}, {baseKind, open, tip2, "Checks fail on main at " + tip2[:7] + "."}}},
		{name: "checks not read", open: tip1, r: baseReads{Tip: tip2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &watchedBase{Tip: tip1, Open: keysOf(tc.open)}
			got := baseEvents(octoApp, "main", b, tc.r, nil)
			if !reflect.DeepEqual(eventsOf(got), tc.want) {
				t.Errorf("events\n got %v\nwant %v", eventsOf(got), tc.want)
			}
			for _, e := range got {
				if e.Repository != octoApp || e.Base != "main" || e.Number != 0 {
					t.Errorf("the event's subject: %+v", e)
				}
			}
			if !slices.Equal(b.Open, keysOf(tc.open)) {
				t.Errorf("open changed to %q", b.Open)
			}
		})
	}
}

// TestTheBaseTipMovesWhileItsChecksPend keeps the failing key of the old tip open while
// the new tip's checks pend, then clears it and opens the new tip's when they fail.
func TestTheBaseTipMovesWhileItsChecksPend(t *testing.T) {
	b := &watchedBase{Tip: tip1, Open: []string{tip1}}
	if got := baseEvents(octoApp, "main", b, baseReads{Tip: tip2, Checks: checksIn(github.ChecksPending)}, nil); len(got) != 0 || b.Tip != tip2 {
		t.Fatalf("pending: %v, tip %s", eventsOf(got), b.Tip)
	}
	if got := baseEvents(octoApp, "main", b, baseReads{Checks: checksIn(github.ChecksNone)}, nil); len(got) != 0 {
		t.Fatalf("none: %v", eventsOf(got))
	}
	got := baseEvents(octoApp, "main", b, baseReads{Checks: failedChecks("build")}, nil)
	want := []event{{baseKind, cleared, tip1, "The branch main has new commits."}, {baseKind, open, tip2, "Checks fail on main at " + tip2[:7] + "."}}
	if !reflect.DeepEqual(eventsOf(got), want) {
		t.Errorf("failed: %v", eventsOf(got))
	}
}

// TestCommentEvents turns comments and reviews into change.review_commented events.
func TestCommentEvents(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	long := strings.Repeat("é", 120)
	nul := "a\x00b" + strings.Repeat("x", maxEventText)
	comments := []github.CommentRead{
		{Kind: github.CommentReview, NodeID: "PRR_approved", Author: "dana", URL: "https://github.com/octo/app/pull/7#pullrequestreview-2", At: at.Add(2 * time.Minute), ReviewState: "approved"},
		{Kind: github.CommentOnIssue, NodeID: "IC_1", Author: "dana", Body: "Looks good.", URL: "https://github.com/octo/app/pull/7#issuecomment-1", At: at},
		{Kind: github.CommentOnLine, NodeID: "PRRC_1", Author: "ci-bot[bot]", Body: "Fix this line.", URL: "https://github.com/octo/app/pull/7#discussion_r1", At: at.Add(time.Minute)},
		{Kind: github.CommentReview, NodeID: "PRR_changes", Author: "dana", URL: "https://github.com/octo/app/pull/7#pullrequestreview-3", At: at.Add(3 * time.Minute), ReviewState: "changes_requested"},
		{Kind: github.CommentReview, NodeID: "PRR_commented", Author: "dana", URL: "https://github.com/octo/app/pull/7#pullrequestreview-4", At: at.Add(4 * time.Minute), ReviewState: "commented"},
		{Kind: github.CommentReview, NodeID: "PRR_dismissed", Author: "dana", URL: "https://github.com/octo/app/pull/7#pullrequestreview-5", At: at.Add(5 * time.Minute), ReviewState: "dismissed"},
		{Kind: github.CommentReview, NodeID: "PRR_body", Author: "dana", Body: "Two points.", URL: "https://github.com/octo/app/pull/7#pullrequestreview-6", At: at.Add(6 * time.Minute), ReviewState: "approved"},
		{Kind: github.CommentOnIssue, NodeID: "IC_ghost", Author: "", Body: "From a deleted account.", URL: "https://github.com/octo/app/pull/7#issuecomment-7", At: at.Add(7 * time.Minute)},
		{Kind: github.CommentOnIssue, NodeID: "IC_long", Author: long, Body: nul, URL: "https://github.com/octo/app/pull/7#issuecomment-8", At: at.Add(8 * time.Minute)},
		{Kind: github.CommentOnIssue, NodeID: "IC_seen", Author: "dana", Body: "Seen.", URL: "https://github.com/octo/app/pull/7#issuecomment-9", At: at.Add(9 * time.Minute)},
		{Kind: github.CommentOnIssue, NodeID: "IC_1", Author: "dana", Body: "Looks good.", URL: "https://github.com/octo/app/pull/7#issuecomment-1", At: at},
	}
	d := &watchedDraft{Seen: map[string]int64{"IC_seen": at.Unix()}}
	got := commentEvents(testSlug, octoApp, 7, d, comments)
	type sent struct{ key, summary, author, text string }
	var have []sent
	for _, e := range got {
		if e.Kind != contracts.EventChangeReviewCommented || e.State != open || e.Number != 7 || e.Repository != octoApp || e.Comment == nil || e.CommentAt.IsZero() {
			t.Fatalf("event %+v", e)
		}
		text := e.Comment.Text
		if e.Key == "IC_long" {
			text = "(long)"
		}
		have = append(have, sent{e.Key, e.Summary, e.Comment.AuthorName, text})
	}
	cut := strings.Repeat("é", 100)
	want := []sent{
		{"IC_1", "dana commented on the pull request.", "dana", "Looks good."},
		{"PRRC_1", "ci-bot[bot] commented on the pull request.", "ci-bot[bot]", "Fix this line."},
		{"PRR_approved", "dana approved the pull request.", "dana", ""},
		{"PRR_changes", "dana requested changes on the pull request.", "dana", ""},
		{"PRR_body", "dana approved the pull request.", "dana", "Two points."},
		{"IC_ghost", "ghost commented on the pull request.", "ghost", "From a deleted account."},
		{"IC_long", cut + " commented on the pull request.", cut, "(long)"},
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("events\n got %v\nwant %v", have, want)
	}
	if last := got[len(got)-1].Comment.Text; utf8.RuneCountInString(last) != maxEventText || strings.Contains(last, "\x00") || !strings.HasPrefix(last, "abx") {
		t.Errorf("the long text has %d characters, starts %q", utf8.RuneCountInString(last), last[:3])
	}
	if got[0].Comment.URL != "https://github.com/octo/app/pull/7#issuecomment-1" {
		t.Errorf("url %s", got[0].Comment.URL)
	}
	if len(d.Seen) != 1 || !d.CommentsSince.IsZero() {
		t.Errorf("the record changed: %+v", d)
	}
}

// TestASummaryIsOneLineOf300Characters makes summaries of check names with line breaks
// and controls, and of many names.
func TestASummaryIsOneLineOf300Characters(t *testing.T) {
	if got := summaryLine(summaries.checksFailed([]string{"build\nall", "lint‮\ttests"})); got != "2 checks failed on the pull request: build all, lint tests." {
		t.Errorf("got %q", got)
	}
	got := summaryLine(summaries.checksFailed(strings.Split(strings.Repeat("check-name,", 60), ",")))
	if n := utf8.RuneCountInString(got); n != maxEventSummary || !strings.HasSuffix(got, "…") {
		t.Errorf("%d characters: %q", n, got)
	}
}

// TestDeliveredKeepsWhatQoryApiaryTook calls the delivered hook with each kind of
// event, and checks the record.
func TestDeliveredKeepsWhatQoryApiaryTook(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	seedWatched(t, e.st, octoApp)
	if err := updateWatched(e.st, octoApp, e.clock(), func(w *watched) error {
		w.Drafts[7] = &watchedDraft{ChangeRequestID: testChangeID, Target: contracts.Target{Collection: octoApp}, BaseBranch: "main", HeadSHA: head1}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hook := watchDelivered(e.out, e.client.Log)
	draft := func() *watchedDraft { return watchedDraftOf(t, e.st, octoApp, 7) }
	base := func() *watchedBase {
		w, err := loadWatched(e.st, octoApp)
		if err != nil {
			t.Fatal(err)
		}
		return w.Bases["main"]
	}

	hook(conflicted("k1", open))
	if got := draft().Open[conflictedKind]; !slices.Equal(got, []string{"k1"}) {
		t.Fatalf("open %q", got)
	}
	hook(conflicted("k2", open))
	if got := draft().Open[conflictedKind]; !slices.Equal(got, []string{"k1", "k2"}) {
		t.Fatalf("a newer key dropped the older one: %q", got)
	}
	hook(conflicted("k0", cleared))
	if got := draft().Open[conflictedKind]; !slices.Equal(got, []string{"k1", "k2"}) {
		t.Errorf("a cleared of another key changed open to %q", got)
	}
	hook(conflicted("k1", cleared))
	if got := draft().Open[conflictedKind]; !slices.Equal(got, []string{"k2"}) {
		t.Errorf("a cleared dropped more than its key: %q", got)
	}
	hook(conflicted("k2", cleared))
	if _, ok := draft().Open[conflictedKind]; ok {
		t.Errorf("open after its cleared: %v", draft().Open)
	}

	hook(baseFailed("t1"))
	if !slices.Equal(base().Open, []string{"t1"}) {
		t.Fatalf("the base's open %q", base().Open)
	}
	other := baseFailed("t0")
	other.State = cleared
	hook(other)
	if !slices.Equal(base().Open, []string{"t1"}) {
		t.Errorf("a cleared of another key changed the base's open to %q", base().Open)
	}
	other.Key = "t1"
	hook(other)
	if len(base().Open) != 0 {
		t.Errorf("the base's open after its cleared %q", base().Open)
	}

	// A comment delivered is seen; comments_since moves with the periodic check alone.
	c := commented()
	c.CommentAt = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	hook(c)
	if d := draft(); d.Seen[c.Key] == 0 || !d.CommentsSince.IsZero() {
		t.Errorf("seen %v, since %v", d.Seen, d.CommentsSince)
	}

	gone := conflicted("k1", open)
	gone.Number = 8
	hook(gone)
	if watchedDraftOf(t, e.st, octoApp, 8) != nil {
		t.Errorf("a pull request not watched was added")
	}
}

// TestAppliedReadsReachQoryApiaryAndOpenTheCondition seeds a watched pull request,
// applies reads where it conflicts and its base fails, has the sender deliver the
// events to the fake Qory Apiary, and checks the record's open conditions, the
// comments' state, and that the same reads then queue nothing.
func TestAppliedReadsReachQoryApiaryAndOpenTheCondition(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.sender = &eventSender{outbox: e.out, apiary: e.client, log: e.client.Log, subject: watchSubjectOf(e.st), delivered: watchDelivered(e.out, e.client.Log), dropped: watchRefused(e.out, e.client.Log)}
	target := contracts.Target{Collection: octoApp, Address: &contracts.TargetAddress{System: "github.com", Path: "octo/app"}}
	if err := updateWatched(e.st, octoApp, e.clock(), func(w *watched) error {
		w.Drafts[7] = &watchedDraft{ChangeRequestID: testChangeID, Target: target, Installation: 42, HeadBranch: testBranch, BaseBranch: "main"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	at := e.clock().Add(-time.Minute)
	reads := watchReads{
		Bases: map[string]baseReads{"main": {Tip: tip1, Checks: failedChecks("build")}},
		Pulls: map[int]pullReads{7: {Pull: pullAt(head1, ptr(false)), Comments: []github.CommentRead{
			{Kind: github.CommentOnIssue, NodeID: "IC_1", Author: "dana", Body: "Looks good.", URL: "https://github.com/octo/app/pull/7#issuecomment-1", At: at},
		}}},
	}
	if err := e.out.applyWatch(octoApp, reads); err != nil {
		t.Fatal(err)
	}
	if n := len(e.waiting(t)); n != 3 {
		t.Fatalf("%d events wait", n)
	}
	for range 3 {
		if wait := e.sender.step(context.Background()); wait != 0 {
			t.Fatalf("waited %v", wait)
		}
	}
	sent := e.apiary.sent(routeWorkItemEvents)
	if len(sent) != 3 || len(e.waiting(t)) != 0 {
		t.Fatalf("sent %d, %d wait", len(sent), len(e.waiting(t)))
	}
	for _, s := range sent {
		if s.body["kind"] != baseKind && s.body["change_request_id"] != testChangeID {
			t.Errorf("the subject of %v", s.body)
		}
	}
	d := watchedDraftOf(t, e.st, octoApp, 7)
	if !slices.Equal(d.Open[conflictedKind], []string{head1 + "/" + tip1}) || d.HeadSHA != head1 || d.Seen["IC_1"] == 0 || !d.CommentsSince.IsZero() {
		t.Errorf("the record %+v", d)
	}
	w, err := loadWatched(e.st, octoApp)
	if err != nil {
		t.Fatal(err)
	}
	if b := w.Bases["main"]; b == nil || !slices.Equal(b.Open, []string{tip1}) || b.Tip != tip1 {
		t.Errorf("the base %+v", b)
	}
	if !watchedSha(e.st, octoApp, head1) || !watchedSha(e.st, octoApp, tip1) {
		t.Errorf("the head or the tip is not watched")
	}
	if err := e.out.applyWatch(octoApp, reads); err != nil {
		t.Fatal(err)
	}
	if got := e.waiting(t); len(got) != 0 {
		t.Errorf("the same reads queued %v", got)
	}
}

// watchEnv is an events environment whose sender uses the watch record's hooks, with
// the pull request 7 of octo/app watched, into main.
func watchEnv(t *testing.T) *eventsEnv {
	t.Helper()
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.sender = &eventSender{outbox: e.out, apiary: e.client, log: e.client.Log, subject: watchSubjectOf(e.st), delivered: watchDelivered(e.out, e.client.Log), dropped: watchRefused(e.out, e.client.Log)}
	target := contracts.Target{Collection: octoApp, Address: &contracts.TargetAddress{System: "github.com", Path: "octo/app"}}
	if err := updateWatched(e.st, octoApp, e.clock(), func(w *watched) error {
		w.Drafts[7] = &watchedDraft{ChangeRequestID: testChangeID, Target: target, Installation: 42, HeadBranch: testBranch, BaseBranch: "main"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

// applyConflict applies the reads of the pull request 7 at head, into main at tip1,
// with GitHub's mergeable.
func applyConflict(t *testing.T, e *eventsEnv, head string, mergeable bool) {
	t.Helper()
	err := e.out.applyWatch(octoApp, watchReads{
		Bases: map[string]baseReads{"main": {Tip: tip1}},
		Pulls: map[int]pullReads{7: {Pull: pullAt(head, &mergeable)}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// sendAll has the sender send every event that waits, the clock moved past each wait.
func sendAll(t *testing.T, e *eventsEnv) {
	t.Helper()
	for range 20 {
		if len(e.waiting(t)) == 0 {
			return
		}
		if wait := e.sender.step(context.Background()); wait > 0 {
			e.advance(wait)
		}
	}
	t.Fatalf("events still wait: %v", e.waiting(t))
}

// sentEvents is the kind, state and key of each event Qory Apiary was sent.
func sentEvents(e *eventsEnv) []event {
	var out []event
	for _, s := range e.apiary.sent(routeWorkItemEvents) {
		out = append(out, event{s.body["kind"].(string), s.body["state"].(string), s.body["key"].(string), ""})
	}
	return out
}

// TestAWaitingOpenIsClearedWhenItsConditionEnds queues a conflict, then reads it ended
// before the open event is sent: the cleared event replaces the open one, and the
// record has nothing open.
func TestAWaitingOpenIsClearedWhenItsConditionEnds(t *testing.T) {
	e := watchEnv(t)
	applyConflict(t, e, head1, false)
	applyConflict(t, e, head1, true)
	k11 := head1 + "/" + tip1
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, []event{{conflictedKind, cleared, k11, "The pull request no longer has merge conflicts with main."}}) {
		t.Fatalf("waiting %v", got)
	}
	sendAll(t, e)
	if got := sentEvents(e); !reflect.DeepEqual(got, []event{{conflictedKind, cleared, k11, ""}}) {
		t.Errorf("sent %v", got)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); len(d.Open) != 0 {
		t.Errorf("open %v", d.Open)
	}
}

// TestAWaitingOpenIsClearedWhenItsKeyMoves queues a conflict, then reads it at a new
// head before the open event is sent: the old key is cleared, then the new one opened.
func TestAWaitingOpenIsClearedWhenItsKeyMoves(t *testing.T) {
	e := watchEnv(t)
	applyConflict(t, e, head1, false)
	applyConflict(t, e, head2, false)
	k11, k21 := head1+"/"+tip1, head2+"/"+tip1
	want := []event{
		{conflictedKind, cleared, k11, "The pull request has new commits."},
		{conflictedKind, open, k21, "The pull request has merge conflicts with main."},
	}
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, want) {
		t.Fatalf("waiting %v", got)
	}
	sendAll(t, e)
	if got := sentEvents(e); !reflect.DeepEqual(got, []event{{conflictedKind, cleared, k11, ""}, {conflictedKind, open, k21, ""}}) {
		t.Errorf("sent %v", got)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); !reflect.DeepEqual(d.Open, map[string][]string{conflictedKind: {k21}}) {
		t.Errorf("open %v", d.Open)
	}
	applyConflict(t, e, head2, false)
	if got := e.waiting(t); len(got) != 0 {
		t.Errorf("the same reads queued %v", got)
	}
}

// TestAnOpenInFlightIsClearedAfter reads a conflict ended while its open event is being
// sent: the open event is delivered, then the cleared one, and the record has nothing
// open.
func TestAnOpenInFlightIsClearedAfter(t *testing.T) {
	e := watchEnv(t)
	applyConflict(t, e, head1, false)
	e.apiary.refuse = func(_ string, n int) (int, string) {
		if n == 1 {
			applyConflict(t, e, head1, true)
		}
		return 0, ""
	}
	e.sender.step(context.Background())
	k11 := head1 + "/" + tip1
	if d := watchedDraftOf(t, e.st, octoApp, 7); !slices.Equal(d.Open[conflictedKind], []string{k11}) {
		t.Fatalf("open after the open event %v", d.Open)
	}
	sendAll(t, e)
	if got := sentEvents(e); !reflect.DeepEqual(got, []event{{conflictedKind, open, k11, ""}, {conflictedKind, cleared, k11, ""}}) {
		t.Errorf("sent %v", got)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); len(d.Open) != 0 {
		t.Errorf("open %v", d.Open)
	}
}

// TestTheSameEventQueuedAgainKeepsItsTries queues an event that Qory Apiary failed,
// then the same event again: it keeps its queued time and its backoff. A changed event
// starts again.
func TestTheSameEventQueuedAgainKeepsItsTries(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.apiary.refuse = func(string, int) (int, string) { return 503, `{"error":"unavailable"}` }
	e.queue(t, conflicted("aaa/bbb", open))
	queued := e.waiting(t)[0].Queued
	e.sender.step(context.Background())
	e.advance(eventFirstBackoff)
	e.sender.step(context.Background())
	e.advance(time.Second)
	e.queue(t, conflicted("aaa/bbb", open))
	if got := e.waiting(t)[0].Queued; got != queued {
		t.Errorf("queued %d, was %d", got, queued)
	}
	if wait := e.sender.step(context.Background()); wait != 2*eventFirstBackoff-time.Second {
		t.Errorf("waited %v, want the backoff left", wait)
	}
	changed := conflicted("aaa/bbb", open)
	changed.Summary += " again"
	e.queue(t, changed)
	if got := e.waiting(t)[0].Queued; got == queued {
		t.Errorf("a changed event kept the queued time")
	}
	if wait := e.sender.step(context.Background()); wait != 0 {
		t.Errorf("a changed event waited %v", wait)
	}
}

// TestWaitingEventsCountAsOpen closes a pull request with a delivered key whose cleared
// event waits, and an open event that waits: only the waiting open is cleared. A
// condition that holds again with the key whose cleared event waits opens it again.
func TestWaitingEventsCountAsOpen(t *testing.T) {
	k11, k21 := head1+"/"+tip1, head2+"/"+tip1
	w := waiting{conflictedKind: {k11: cleared, k21: open}}
	d := &watchedDraft{BaseBranch: "main", HeadSHA: head2, Open: map[string][]string{conflictedKind: {k11}}}
	got := pullEvents(octoApp, 7, d, &watchedBase{Tip: tip1}, pullReads{Pull: &github.PullRead{State: "closed", HeadSHA: head2}}, w, time.Now())
	if !reflect.DeepEqual(eventsOf(got), []event{{conflictedKind, cleared, k21, "The pull request was closed."}, {closedKind, open, head2, "The pull request was closed."}}) {
		t.Errorf("closed: %v", eventsOf(got))
	}
	d = &watchedDraft{BaseBranch: "main", HeadSHA: head1, Open: map[string][]string{conflictedKind: {k11}}}
	got = pullEvents(octoApp, 7, d, &watchedBase{Tip: tip1}, pullReads{Pull: pullAt(head1, ptr(false))}, waiting{conflictedKind: {k11: cleared}}, time.Now())
	if !reflect.DeepEqual(eventsOf(got), []event{{conflictedKind, open, k11, "The pull request has merge conflicts with main."}}) {
		t.Errorf("holds again: %v", eventsOf(got))
	}
}

// TestABaseIsKeptWhileItsFailureMayBeOpen has the checks of release, which no open pull
// request goes into, fail: the base is kept while its open event waits, once it is
// delivered, and while its cleared event waits, and dropped once that one is delivered.
// A record left with such a base alone is kept for good, and a pull request closed 30
// days before is kept while its condition is open.
func TestABaseIsKeptWhileItsFailureMayBeOpen(t *testing.T) {
	e := watchEnv(t)
	kept := func(when string) *watchedBase {
		t.Helper()
		w, err := loadWatched(e.st, octoApp)
		if err != nil {
			t.Fatal(err)
		}
		if w.Bases["release"] == nil {
			t.Fatalf("%s: release was dropped", when)
		}
		return w.Bases["release"]
	}
	apply := func(r baseReads) {
		t.Helper()
		if err := e.out.applyWatch(octoApp, watchReads{Bases: map[string]baseReads{"release": r}}); err != nil {
			t.Fatal(err)
		}
	}
	apply(baseReads{Tip: tip1, Checks: failedChecks("build")})
	kept("the open event waits")
	if err := updateWatched(e.st, octoApp, e.clock(), func(*watched) error { return nil }); err != nil {
		t.Fatal(err)
	}
	kept("another update while the open event waits")
	sendAll(t, e)
	if b := kept("the open event delivered"); !slices.Equal(b.Open, []string{tip1}) {
		t.Fatalf("open %q", b.Open)
	}
	apply(baseReads{Checks: checksIn(github.ChecksPassed)})
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, []event{{baseKind, cleared, tip1, "Checks pass on release."}}) {
		t.Fatalf("waiting %v", got)
	}
	kept("the cleared event waits")
	sendAll(t, e)
	if w, err := loadWatched(e.st, octoApp); err != nil || w.Bases["release"] != nil {
		t.Errorf("release is kept once its failure is cleared: %v", err)
	}

	now := e.clock()
	alone := &watched{Bases: map[string]*watchedBase{"release": {Tip: tip1}}}
	if ttl, ok := alone.keptFor(now, nil, map[string]map[string]string{"release": {tip1: open}}); !ok || ttl != 0 {
		t.Errorf("a base whose open event waits: kept %v for %v", ok, ttl)
	}
	old := &watched{Drafts: map[int]*watchedDraft{7: {ClosedAt: now.Add(-closedKept), Open: map[string][]string{conflictedKind: {head1 + "/" + tip1}}}}, Bases: map[string]*watchedBase{}}
	old.prune(now, nil, nil)
	if ttl, ok := old.keptFor(now, nil, nil); old.Drafts[7] == nil || !ok || ttl != 0 {
		t.Errorf("a pull request closed 30 days before with a condition open: %+v, kept %v for %v", old.Drafts, ok, ttl)
	}
	old.Drafts[7].Open = nil
	old.prune(now, map[int]waiting{7: {conflictedKind: {head1 + "/" + tip1: open}}}, nil)
	if old.Drafts[7] == nil {
		t.Error("a pull request closed 30 days before with an open event waiting was dropped")
	}
	old.prune(now, nil, nil)
	if old.Drafts[7] != nil {
		t.Error("a pull request closed 30 days before with nothing open is kept")
	}
}

// TestAReadThatBeganBeforeTheLastAppliedIsLeftOut applies a read of the pull request 7
// and its base that began at a time, then one that began a minute before it, as the
// read of a recheck or of the periodic check that ends after a delivery's: the older
// read changes nothing, though its comment is queued. A read with no time, and one that
// began at the same time, are applied.
func TestAReadThatBeganBeforeTheLastAppliedIsLeftOut(t *testing.T) {
	e := watchEnv(t)
	newer := e.clock()
	apply := func(r watchReads) {
		t.Helper()
		if err := e.out.applyWatch(octoApp, r); err != nil {
			t.Fatal(err)
		}
	}
	apply(watchReads{
		Bases: map[string]baseReads{"main": {Tip: tip2, Checks: checksIn(github.ChecksPassed)}},
		Pulls: map[int]pullReads{7: {Pull: pullAt(head2, ptr(false)), Behind: ptr(0), Checks: failedChecks("build")}},
		At:    newer,
	})
	before := eventsOf(e.waiting(t))
	apply(watchReads{
		Bases: map[string]baseReads{"main": {Tip: tip1, Checks: failedChecks("build")}},
		Pulls: map[int]pullReads{7: {Pull: pullAt(head1, ptr(true)), Behind: ptr(0), Checks: checksIn(github.ChecksPassed), Comments: []github.CommentRead{
			{Kind: github.CommentOnIssue, NodeID: "IC_1", Author: "dana", URL: "https://github.com/octo/app/pull/7#issuecomment-1", At: newer},
		}}},
		At: newer.Add(-time.Minute),
	})
	got := eventsOf(e.waiting(t))
	want := append(before, event{contracts.EventChangeReviewCommented, open, "IC_1", "dana commented on the pull request."})
	if !reflect.DeepEqual(got, want) {
		t.Errorf("waiting %v, want %v", got, want)
	}
	w, err := loadWatched(e.st, octoApp)
	if err != nil {
		t.Fatal(err)
	}
	if d, b := w.Drafts[7], w.Bases["main"]; d.HeadSHA != head2 || !d.ReadAt.Equal(newer) || b.Tip != tip2 || !b.ReadAt.Equal(newer) {
		t.Errorf("the record %+v, the base %+v", d, b)
	}
	// A pull request whose base a newer read applied is left out too: how far it is
	// behind was read against an older tip.
	apply(watchReads{Bases: map[string]baseReads{"main": {Tip: tip2, Checks: checksIn(github.ChecksPassed)}}, At: newer.Add(time.Minute)})
	apply(watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head2, ptr(true)), Behind: ptr(0)}}, At: newer.Add(time.Second)})
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, want) {
		t.Errorf("waiting %v, want %v", got, want)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); !d.ReadAt.Equal(newer) {
		t.Errorf("the pull request's read time %v", d.ReadAt)
	}
	apply(watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head2, ptr(true))}}})
	apply(watchReads{Bases: map[string]baseReads{"main": {Checks: failedChecks("build")}}, At: newer.Add(time.Minute)})
	got = eventsOf(e.waiting(t))
	if !slices.Contains(got, event{conflictedKind, cleared, head2 + "/" + tip2, "The pull request no longer has merge conflicts with main."}) ||
		!slices.Contains(got, event{baseKind, open, tip2, "Checks fail on main at " + shortSha(tip2) + "."}) {
		t.Errorf("the reads with no time and at the same time were not applied: %v", got)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); !d.ReadAt.Equal(newer) {
		t.Errorf("a read with no time set the time: %+v", d)
	}
}

// TestThePeriodicCheckForgetsTheCommentsSeenLongAgo keeps comment keys seen two hours
// and half an hour before comments_since, and checks a read of the periodic check
// forgets the first alone, and any other read neither.
func TestThePeriodicCheckForgetsTheCommentsSeenLongAgo(t *testing.T) {
	e := watchEnv(t)
	since := e.clock()
	if err := updateWatched(e.st, octoApp, e.clock(), func(w *watched) error {
		d := w.Drafts[7]
		d.CommentsSince = since
		d.Seen = map[string]int64{"IC_old": since.Add(-2 * time.Hour).Unix(), "IC_new": since.Add(-30 * time.Minute).Unix()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.out.applyWatch(octoApp, watchReads{Pulls: map[int]pullReads{7: {}}}); err != nil {
		t.Fatal(err)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); len(d.Seen) != 2 {
		t.Errorf("a read forgot %v", d.Seen)
	}
	if err := e.out.applyWatch(octoApp, watchReads{Pulls: map[int]pullReads{7: {}}, Sweep: true}); err != nil {
		t.Fatal(err)
	}
	if d := watchedDraftOf(t, e.st, octoApp, 7); len(d.Seen) != 1 || d.Seen["IC_new"] == 0 {
		t.Errorf("seen %v", d.Seen)
	}
}

// TestAClearedDroppedAfterANewerKeyIsDeliveredIsSentAgain has the conflict's key move
// from k11 to k21: Qory Apiary answers 503 to the cleared event of k11 while it takes
// the open event of k21, and the cleared event is dropped after 24 hours. The record
// keeps both keys open, so the next read queues the cleared event of k11 again, and a
// delivered cleared event forgets that key alone.
func TestAClearedDroppedAfterANewerKeyIsDeliveredIsSentAgain(t *testing.T) {
	e := watchEnv(t)
	k11, k21 := head1+"/"+tip1, head2+"/"+tip1
	applyConflict(t, e, head1, false)
	sendAll(t, e)
	e.advance(time.Second)
	e.apiary.refuse = func(_ string, n int) (int, string) {
		if n == 2 || n == 4 {
			return 503, `{"error":"unavailable"}`
		}
		return 0, ""
	}
	applyConflict(t, e, head2, false)
	e.sender.step(context.Background())
	e.sender.step(context.Background())
	if d := watchedDraftOf(t, e.st, octoApp, 7); !reflect.DeepEqual(d.Open[conflictedKind], []string{k11, k21}) {
		t.Fatalf("open while the cleared event of k11 waits: %v", d.Open)
	}
	e.advance(eventRetryFor)
	e.sender.step(context.Background())
	if got := e.waiting(t); len(got) != 0 {
		t.Fatalf("waiting %v", eventsOf(got))
	}
	applyConflict(t, e, head2, false)
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, []event{{conflictedKind, cleared, k11, "The pull request has new commits."}}) {
		t.Fatalf("waiting %v", got)
	}
	sendAll(t, e)
	if d := watchedDraftOf(t, e.st, octoApp, 7); !reflect.DeepEqual(d.Open, map[string][]string{conflictedKind: {k21}}) {
		t.Errorf("open %v", d.Open)
	}
}

// TestAKeyMovedAsItsOpenIsDeliveredIsCleared has Qory Apiary take the open event of
// k11 while a new head moves the key to k21, the transitions running between the 204
// and the delivered hook: k11 is cleared, then k21 opened.
func TestAKeyMovedAsItsOpenIsDeliveredIsCleared(t *testing.T) {
	e := watchEnv(t)
	k11, k21 := head1+"/"+tip1, head2+"/"+tip1
	applyConflict(t, e, head1, false)
	hook := e.sender.delivered
	moved := false
	e.sender.delivered = func(en eventEntry) {
		if !moved {
			moved = true
			applyConflict(t, e, head2, false)
		}
		hook(en)
	}
	e.sender.step(context.Background())
	want := []event{
		{conflictedKind, cleared, k11, "The pull request has new commits."},
		{conflictedKind, open, k21, "The pull request has merge conflicts with main."},
	}
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, want) {
		t.Fatalf("waiting %v", got)
	}
	sendAll(t, e)
	if d := watchedDraftOf(t, e.st, octoApp, 7); !reflect.DeepEqual(d.Open, map[string][]string{conflictedKind: {k21}}) {
		t.Errorf("open %v", d.Open)
	}
}

// TestARefusedEventIsNotSentAgain has Qory Apiary refuse an open event, a comment's
// event and a cleared event: each counts as handled, and the same reads queue nothing
// again, while a new key is queued as usual. An event dropped on a 404 is queued again.
func TestARefusedEventIsNotSentAgain(t *testing.T) {
	e := watchEnv(t)
	k11, k21 := head1+"/"+tip1, head2+"/"+tip1
	e.apiary.refuse = func(_ string, n int) (int, string) {
		switch n {
		case 1, 3:
			return 400, `{"error":"invalid_request"}`
		case 4:
			return 413, `{"error":"too_large"}`
		case 5:
			return 404, `{"error":"not_found"}`
		}
		return 0, ""
	}
	apply := func(r watchReads) {
		t.Helper()
		if err := e.out.applyWatch(octoApp, r); err != nil {
			t.Fatal(err)
		}
	}
	draft := func() *watchedDraft { return watchedDraftOf(t, e.st, octoApp, 7) }

	applyConflict(t, e, head1, false)
	sendAll(t, e)
	if d := draft(); len(d.Open) != 0 || d.Refused[conflictedKind] != k11 {
		t.Fatalf("open %v, refused %v", d.Open, d.Refused)
	}
	applyConflict(t, e, head1, false)
	if got := e.waiting(t); len(got) != 0 {
		t.Fatalf("a refused open was queued again: %v", eventsOf(got))
	}
	applyConflict(t, e, head2, false)
	sendAll(t, e)
	if d := draft(); !slices.Equal(d.Open[conflictedKind], []string{k21}) {
		t.Fatalf("a new key was not opened: %v", d.Open)
	}

	at := e.clock().Add(-time.Hour)
	comment := github.CommentRead{Kind: github.CommentOnIssue, NodeID: "IC_1", Author: "dana", URL: "https://github.com/octo/app/pull/7#issuecomment-1", At: at}
	apply(watchReads{Pulls: map[int]pullReads{7: {Comments: []github.CommentRead{comment}}}})
	sendAll(t, e)
	apply(watchReads{Pulls: map[int]pullReads{7: {Comments: []github.CommentRead{comment}, AllComments: true}}, At: e.clock()})
	if got := e.waiting(t); len(got) != 0 {
		t.Fatalf("a refused comment was queued again: %v", eventsOf(got))
	}
	if d := draft(); d.Seen["IC_1"] == 0 || !d.CommentsSince.Equal(e.clock()) {
		t.Fatalf("seen %v, comments_since %v", d.Seen, d.CommentsSince)
	}

	applyConflict(t, e, head2, true)
	sendAll(t, e)
	if d := draft(); len(d.Open) != 0 || d.Refused[conflictedKind] != k21 {
		t.Fatalf("after a refused cleared: open %v, refused %v", d.Open, d.Refused)
	}
	applyConflict(t, e, head2, true)
	if got := e.waiting(t); len(got) != 0 {
		t.Fatalf("a refused cleared was queued again: %v", eventsOf(got))
	}

	checks := watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head2, nil), Checks: failedChecks("build")}}}
	apply(checks)
	sendAll(t, e)
	apply(checks)
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, []event{{checksKind, open, head2, "1 check failed on the pull request: build."}}) {
		t.Fatalf("an event dropped on a 404 is not queued again: %v", got)
	}
	sendAll(t, e)

	// The base's failure, refused, is not queued again; a new tip's is.
	e.apiary.refuse = func(string, int) (int, string) { return 400, `{"error":"invalid_request"}` }
	base := func(tip string) watchReads {
		return watchReads{Bases: map[string]baseReads{"main": {Tip: tip, Checks: failedChecks("build")}}}
	}
	apply(base(tip1))
	sendAll(t, e)
	w, err := loadWatched(e.st, octoApp)
	if err != nil {
		t.Fatal(err)
	}
	if b := w.Bases["main"]; len(b.Open) != 0 || b.Refused != tip1 {
		t.Fatalf("the base %+v", b)
	}
	apply(base(tip1))
	if got := e.waiting(t); len(got) != 0 {
		t.Fatalf("a refused failure of the base was queued again: %v", eventsOf(got))
	}
	apply(base(tip2))
	if got := eventsOf(e.waiting(t)); !reflect.DeepEqual(got, []event{{baseKind, open, tip2, "Checks fail on main at " + shortSha(tip2) + "."}}) {
		t.Errorf("a new tip's failure: %v", got)
	}
}

// TestTheEndOfAClosedPullRequestIsPendingFor30Days: the end event of a closed pull
// request is pending until Qory Apiary takes or refuses it, and for [closedKept] at most,
// so a pull request whose event is dropped on every try, as while Qory Apiary answers
// 404, is not read for good; prune then drops it. A merged pull request looks at
// change.accepted alone, one closed without a merge at change.closed alone.
func TestTheEndOfAClosedPullRequestIsPendingFor30Days(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	hour := now.Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		closedAt time.Time
		merged   bool
		open     string
		refused  string
		want     bool
	}{
		{name: "open", want: false},
		{name: "closed, nothing taken", closedAt: hour, want: true},
		{name: "closed, nothing taken, 30 days before", closedAt: now.Add(-closedKept), want: false},
		{name: "closed, change.closed taken", closedAt: hour, open: closedKind, want: false},
		{name: "closed, change.closed refused", closedAt: hour, refused: closedKind, want: false},
		{name: "merged, change.closed taken", closedAt: hour, merged: true, open: closedKind, want: true},
		{name: "merged, change.closed refused", closedAt: hour, merged: true, refused: closedKind, want: true},
		{name: "merged, change.accepted taken", closedAt: hour, merged: true, open: acceptedKind, want: false},
		{name: "merged, change.accepted refused", closedAt: hour, merged: true, refused: acceptedKind, want: false},
	} {
		d := &watchedDraft{ClosedAt: tc.closedAt, Merged: tc.merged}
		if tc.open != "" {
			d.Open = map[string][]string{tc.open: {head1}}
		}
		if tc.refused != "" {
			d.Refused = map[string]string{tc.refused: head1}
		}
		if got := d.endPending(now); got != tc.want {
			t.Errorf("%s: pending %t, want %t", tc.name, got, tc.want)
		}
	}
	w := &watched{Drafts: map[int]*watchedDraft{7: {ClosedAt: now.Add(-closedKept)}}, Bases: map[string]*watchedBase{}}
	w.prune(now, nil, nil)
	if w.Drafts[7] != nil {
		t.Error("a pull request closed 30 days before whose end Qory Apiary never took is kept")
	}
	w = &watched{Drafts: map[int]*watchedDraft{7: {ClosedAt: hour}}, Bases: map[string]*watchedBase{}}
	if ttl, ok := w.keptFor(now, nil, nil); !ok || ttl != closedKept-time.Hour {
		t.Errorf("a pull request whose end is pending: kept %v for %v, want until 30 days after its close", ok, ttl)
	}
}

// TestAMergeReadWithNoMergeCommitSendsNothing reads a merged pull request whose merge
// commit GitHub did not return: it sends nothing, and its end stays pending, so the next
// read sends change.accepted.
func TestAMergeReadWithNoMergeCommitSendsNothing(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	d := &watchedDraft{BaseBranch: "main", HeadSHA: head1}
	b := &watchedBase{Tip: tip1}
	merged := closedAt(head1, "")
	merged.Merged = true
	if got := pullEvents(octoApp, 7, d, b, pullReads{Pull: merged}, nil, now); len(got) != 0 {
		t.Errorf("events %v", eventsOf(got))
	}
	if !d.Merged || !d.endPending(now) {
		t.Errorf("merged %t, pending %t", d.Merged, d.endPending(now))
	}
	got := pullEvents(octoApp, 7, d, b, pullReads{Pull: closedAt(head1, merge1)}, nil, now)
	if !reflect.DeepEqual(eventsOf(got), []event{{acceptedKind, open, merge1, "The pull request was merged."}}) {
		t.Errorf("events %v", eventsOf(got))
	}
}

// TestClosedReopenedAndClosedAgainOpensChangeClosedAgain closes a pull request, has Qory
// Apiary take change.closed, reopens it, has Qory Apiary take the cleared event, and
// closes it again at the same head: change.closed opens again with the same key.
func TestClosedReopenedAndClosedAgainOpensChangeClosedAgain(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	d := &watchedDraft{BaseBranch: "main", HeadSHA: head1}
	b := &watchedBase{Tip: tip1}
	closed := []event{{closedKind, open, head1, "The pull request was closed."}}
	if got := pullEvents(octoApp, 7, d, b, pullReads{Pull: closedAt(head1, "")}, nil, now); !reflect.DeepEqual(eventsOf(got), closed) {
		t.Fatalf("closed: %v", eventsOf(got))
	}
	d.took(closedKind, open, head1)
	got := pullEvents(octoApp, 7, d, b, pullReads{Pull: pullAt(head1, nil)}, nil, now)
	if !reflect.DeepEqual(eventsOf(got), []event{{closedKind, cleared, head1, "The pull request was reopened."}}) || !d.ClosedAt.IsZero() {
		t.Fatalf("reopened: %v, closed_at %v", eventsOf(got), d.ClosedAt)
	}
	d.took(closedKind, cleared, head1)
	if got := pullEvents(octoApp, 7, d, b, pullReads{Pull: closedAt(head1, "")}, nil, now); !reflect.DeepEqual(eventsOf(got), closed) {
		t.Errorf("closed again: %v", eventsOf(got))
	}
}

// TestARefusedEndEventCountsAsTaken has Qory Apiary refuse the change.closed of a closed
// pull request with 400: the end is no longer pending, and the same read queues nothing
// again.
func TestARefusedEndEventCountsAsTaken(t *testing.T) {
	e := watchEnv(t)
	e.apiary.refuse = func(string, int) (int, string) { return 400, `{"error":"invalid_request"}` }
	read := watchReads{Pulls: map[int]pullReads{7: {Pull: closedAt(head1, "")}}}
	if err := e.out.applyWatch(octoApp, read); err != nil {
		t.Fatal(err)
	}
	sendAll(t, e)
	d := watchedDraftOf(t, e.st, octoApp, 7)
	if d.Refused[closedKind] != head1 || d.endPending(e.clock()) {
		t.Fatalf("refused %v, pending %t", d.Refused, d.endPending(e.clock()))
	}
	if err := e.out.applyWatch(octoApp, read); err != nil {
		t.Fatal(err)
	}
	if got := e.waiting(t); len(got) != 0 {
		t.Errorf("a refused end event was queued again: %v", eventsOf(got))
	}
}
