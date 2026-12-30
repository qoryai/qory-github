package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// watchFake is what the stand-in GitHub answers to the reads of a watched pull request
// in acme/widgets, under f.mu: the tips of its branches, by name; behind_by of each
// compare, by base...head; the check runs and the commit statuses of each commit, by
// sha; and the comments and reviews of each pull request, by the path after the
// repository, as issues/1/comments, pulls/1/comments or pulls/1/reviews, which the
// stand-in lists whatever the query. A branch with no tip is GitHub's 404.
type watchFake struct {
	tips         map[string]string
	behind       map[string]int
	runs         map[string][]map[string]any
	statuses     map[string][]map[string]any
	pullComments map[string][]map[string]any
	// jobs are the jobs of GitHub Actions, by id, and logAt the address that the download
	// of a job's log is redirected to, 404 when it is not set. logMint is the status of the
	// mint of the token that reads them, zero for 201, and logAuth the Authorization of
	// each request for a job.
	jobs    map[string]string
	logAt   map[string]string
	logMint int
	logAuth []string
}

// commentsShape is the path after acme/widgets of a list of a pull request's comments
// or reviews.
var commentsShape = regexp.MustCompile(`^(issues|pulls)/[0-9]+/comments$|^pulls/[0-9]+/reviews$`)

// watchRoute reports whether path is one of the reads of acme/widgets that [watchFake]
// answers, and the rest of the path after the repository.
func watchRoute(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/repos/acme/widgets/")
	if !ok {
		return "", false
	}
	if commentsShape.MatchString(rest) {
		return rest, true
	}
	for _, p := range []string{"git/ref/heads/", "compare/", "commits/", "actions/jobs/"} {
		if strings.HasPrefix(rest, p) {
			return rest, true
		}
	}
	return "", false
}

// watchAPI answers a read [watchRoute] names. f.mu is held.
func (f *fakeGitHub) watchAPI(w http.ResponseWriter, r *http.Request, rest string) {
	enc := json.NewEncoder(w)
	notFound := func() {
		w.WriteHeader(404)
		io.WriteString(w, `{"message":"Not Found"}`)
	}
	if r.Method != http.MethodGet {
		notFound()
		return
	}
	switch {
	case strings.HasPrefix(rest, "git/ref/heads/"):
		tip, ok := f.tips[strings.TrimPrefix(rest, "git/ref/heads/")]
		if !ok {
			notFound()
			return
		}
		enc.Encode(map[string]any{"object": map[string]any{"sha": tip, "type": "commit"}})
	case strings.HasPrefix(rest, "compare/"):
		enc.Encode(map[string]any{"behind_by": f.behind[strings.TrimPrefix(rest, "compare/")], "commits": []any{}})
	case strings.HasPrefix(rest, "commits/") && strings.HasSuffix(rest, "/check-runs"):
		runs := append([]map[string]any{}, f.runs[strings.TrimSuffix(strings.TrimPrefix(rest, "commits/"), "/check-runs")]...)
		enc.Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
	case strings.HasPrefix(rest, "commits/") && strings.HasSuffix(rest, "/status"):
		statuses := append([]map[string]any{}, f.statuses[strings.TrimSuffix(strings.TrimPrefix(rest, "commits/"), "/status")]...)
		enc.Encode(map[string]any{"state": "pending", "statuses": statuses})
	case strings.HasPrefix(rest, "actions/jobs/"):
		f.logAuth = append(f.logAuth, r.Header.Get("Authorization"))
		id, log := strings.CutSuffix(strings.TrimPrefix(rest, "actions/jobs/"), "/logs")
		switch {
		case log && f.logAt[id] != "":
			w.Header().Set("Location", f.logAt[id])
			w.WriteHeader(302)
		case !log && f.jobs[id] != "":
			io.WriteString(w, f.jobs[id])
		default:
			notFound()
		}
	case commentsShape.MatchString(rest):
		enc.Encode(append([]map[string]any{}, f.pullComments[rest]...))
	default:
		notFound()
	}
}

// failedRun is a check run named name that completed with failure.
func failedRun(name string) map[string]any {
	return map[string]any{"name": name, "status": "completed", "conclusion": "failure"}
}

// newWatchFake is a [watchFake] with nothing in it.
func newWatchFake() watchFake {
	return watchFake{tips: map[string]string{}, behind: map[string]int{}, runs: map[string][]map[string]any{}, statuses: map[string][]map[string]any{}, pullComments: map[string][]map[string]any{}, jobs: map[string]string{}, logAt: map[string]string{}}
}

// newWatchWired is the adapter whole with an outbox of work item events and its sender,
// which sends them to the fake Qory Apiary and keeps in the watch record what it took.
// The installation 42 is linked, and reaches acme/widgets. A pull request whose
// mergeable GitHub had not computed is read again after 20, 40 and 60 ms, then hourly;
// the reads stop with the test.
func newWatchWired(t *testing.T) *wired {
	t.Helper()
	w := newChangeWired(t)
	if err := grantedLink(w.st, 42, testConnection, linkLive); err != nil {
		t.Fatal(err)
	}
	w.adapter.events = newOutbox(w.st, nil, func() string { return testSlug })
	w.adapter.rechecks.at = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond}
	w.adapter.rechecks.every = time.Hour
	t.Cleanup(w.adapter.stopRechecks)
	w.gh.mu.Lock()
	w.gh.watchFake = newWatchFake()
	w.gh.mu.Unlock()
	s := &eventSender{outbox: w.adapter.events, apiary: w.client, log: w.client.Log, subject: watchSubjectOf(w.st), logs: w.adapter.checkLogs, delivered: watchDelivered(w.adapter.events, w.client.Log), dropped: watchRefused(w.adapter.events, w.client.Log)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

// watchPull records the pull request number of acme/widgets as watched, opened by a
// change request entry, with its head at head into base, and gives the stand-in GitHub
// that pull request, a draft, with mergeable, and the merge commit sha(900+number) once
// a test merges it.
func (w *wired) watchPull(t *testing.T, number int, head, base string, mergeable *bool) {
	t.Helper()
	entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
	data, err := github.ParsePullRequestData(entry.Data)
	if err != nil {
		t.Fatal(err)
	}
	data.BaseBranch = base
	if err := watchDraft(w.st, w.adapter.clock(), entry, 42, data, github.DraftResult{Number: number, State: github.DraftStateOpen, HeadSHA: head}); err != nil {
		t.Fatal(err)
	}
	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()
	w.gh.pulls = append(w.gh.pulls, &ghPullRec{repo: "acme/widgets", head: testBranch + "-" + strconv.Itoa(number), base: base, number: number, sha: head, mergeable: mergeable, draft: true, mergeSHA: sha(900 + number)})
}

// setPull changes the stand-in's pull request number with change.
func (w *wired) setPull(number int, change func(p *ghPullRec)) {
	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()
	for _, p := range w.gh.pulls {
		if p.number == number {
			change(p)
		}
	}
}

// fake changes what the stand-in answers to the reads of a watched pull request.
func (w *wired) fake(change func(f *watchFake)) {
	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()
	change(&w.gh.watchFake)
}

// ghRequests is how many requests the stand-in GitHub answered that contain part.
func (w *wired) ghRequests(part string) int {
	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()
	n := 0
	for _, r := range w.gh.requests {
		if strings.Contains(r, part) {
			n++
		}
	}
	return n
}

// workItemEvents are the work item events the fake Qory Apiary took, in order.
func (w *wired) workItemEvents(t *testing.T) []contracts.WorkItemEvent {
	t.Helper()
	var out []contracts.WorkItemEvent
	for _, r := range w.apiary.sent(routeWorkItemEvents) {
		var e contracts.WorkItemEvent
		if err := json.Unmarshal(r.raw, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// eventsSent waits until the fake took n work item events and the outbox is empty, and
// returns them.
func (w *wired) eventsSent(t *testing.T, n int) []contracts.WorkItemEvent {
	t.Helper()
	eventually(t, fmt.Sprintf("%d work item events", n), func() bool {
		got, _, err := w.adapter.events.waiting()
		return err == nil && len(got) == 0 && len(w.workItemEvents(t)) >= n
	})
	got := w.workItemEvents(t)
	if len(got) != n {
		t.Fatalf("%d work item events, want %d: %+v", len(got), n, got)
	}
	return got
}

// brief is an event as kind state key: summary.
func brief(e contracts.WorkItemEvent) string {
	return e.Kind + " " + e.State + " " + e.Key + ": " + e.Summary
}

// briefs are the events as [brief] has them, sorted.
func briefs(es []contracts.WorkItemEvent) []string {
	var out []string
	for _, e := range es {
		out = append(out, brief(e))
	}
	slices.Sort(out)
	return out
}

// guidOf is the delivery GUID numbered n.
func guidOf(n int) string { return fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n) }

// widgetsRepo is acme/widgets as a delivery has it.
func widgetsRepo() map[string]any {
	return map[string]any{"id": widgetsID, "full_name": "acme/widgets", "default_branch": "main", "node_id": nodeID("acme/widgets")}
}

// pullEvent is the pull_request event of the installation 42 with action on the pull
// request number of acme/widgets.
func pullEvent(action string, number int) map[string]any {
	return map[string]any{"action": action, "number": number, "pull_request": map[string]any{"number": number}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}
}

// deliverDone delivers event with body as w.deliver does, and fails unless the worker
// marked it done.
func (w *wired) deliverDone(t *testing.T, event, guid string, body map[string]any) {
	t.Helper()
	w.deliver(t, event, guid, body)
	if s := state(w.st, guid); s != store.Done {
		t.Fatalf("%s %s: %s", event, guid, s)
	}
}

var (
	isTrue, isFalse = func() *bool { b := true; return &b }(), func() *bool { b := false; return &b }()
)

// TestAPullRequestEventSendsItsConditionsAndClosedClearsThem delivers synchronize for a
// watched pull request that conflicts with main, is 2 commits behind it, and whose
// build failed: three events open, each naming the change request. The record has the
// head and the base's tip. Once they are delivered, closed, for a pull request GitHub
// returns merged, clears all three and sends change.accepted with the merge commit.
func TestAPullRequestEventSendsItsConditionsAndClosedClearsThem(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isFalse)
	w.fake(func(f *watchFake) {
		f.tips["main"], f.behind[sha(6)+"..."+sha(5)] = sha(6), 2
		f.runs[sha(5)] = []map[string]any{failedRun("build")}
	})
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("synchronize", 1))
	got := w.eventsSent(t, 3)
	key := sha(5) + "/" + sha(6)
	want := []string{
		"change.checks_failed open " + sha(5) + ": 1 check failed on the pull request: build.",
		"change.conflicted open " + key + ": The pull request has merge conflicts with main.",
		"change.out_of_date open " + key + ": The pull request is 2 commits behind main.",
	}
	if !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	for _, e := range got {
		if e.ChangeRequestID != testChangeID || e.Target == nil || e.Target.Collection != widgetsRef || e.CollectionRef != "" {
			t.Errorf("the event's subject: %+v", e)
		}
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 1); d.HeadSHA != sha(5) || !watchedSha(w.st, widgetsRef, sha(6)) {
		t.Errorf("the record: %+v", d)
	}
	eventually(t, "the opens kept", func() bool { return len(watchedDraftOf(t, w.st, widgetsRef, 1).Open) == 3 })
	w.setPull(1, func(p *ghPullRec) { p.merged = true })
	w.deliverDone(t, "pull_request", guidOf(2), pullEvent("closed", 1))
	got = w.eventsSent(t, 7)[3:]
	want = []string{
		"change.accepted open " + sha(901) + ": The pull request was merged.",
		"change.checks_failed cleared " + sha(5) + ": The pull request was merged.",
		"change.conflicted cleared " + key + ": The pull request was merged.",
		"change.out_of_date cleared " + key + ": The pull request was merged.",
	}
	if !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 1); d.ClosedAt.IsZero() {
		t.Errorf("the pull request is not closed in the record: %+v", d)
	}
}

// TestOnlyTheWatchedActionsOfAWatchedPullRequestReadGitHub delivers each action of
// pull_request: opened, reopened, synchronize, ready_for_review, converted_to_draft, and
// edited with a new base read the pull request and send its conflict; edited without a
// new base, labeled, and any action on a pull request serve does not watch, read nothing
// and send nothing.
func TestOnlyTheWatchedActionsOfAWatchedPullRequestReadGitHub(t *testing.T) {
	newBase := pullEvent("edited", 1)
	newBase["changes"] = map[string]any{"base": map[string]any{"ref": map[string]any{"from": "dev"}}}
	newTitle := pullEvent("edited", 1)
	newTitle["changes"] = map[string]any{"title": map[string]any{"from": "Old"}}
	for _, c := range []struct {
		name string
		body map[string]any
		read bool
	}{
		{"opened", pullEvent("opened", 1), true},
		{"reopened", pullEvent("reopened", 1), true},
		{"synchronize", pullEvent("synchronize", 1), true},
		{"ready_for_review", pullEvent("ready_for_review", 1), true},
		{"converted_to_draft", pullEvent("converted_to_draft", 1), true},
		{"edited base", newBase, true},
		{"edited title", newTitle, false},
		{"labeled", pullEvent("labeled", 1), false},
		{"not watched", pullEvent("synchronize", 2), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWatchWired(t)
			w.watchPull(t, 1, sha(5), "main", isFalse)
			w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
			w.deliverDone(t, "pull_request", guid1, c.body)
			if !c.read {
				if n := w.ghRequests("/repos/") + w.ghRequests("access_tokens"); n != 0 {
					t.Errorf("%d requests to GitHub", n)
				}
				if got, _, _ := w.adapter.events.waiting(); len(got) != 0 || len(w.workItemEvents(t)) != 0 {
					t.Errorf("events queued or sent: %v", got)
				}
				return
			}
			got := w.eventsSent(t, 1)
			if brief(got[0]) != "change.conflicted open "+sha(5)+"/"+sha(6)+": The pull request has merge conflicts with main." {
				t.Errorf("event %q", brief(got[0]))
			}
		})
	}
}

// TestADeliveryAboutACommitNotWatchedIsDroppedOnArrival posts check_suite completed,
// check_run created and status for a commit of acme/widgets, whose watched pull request
// is closed, and a check_suite of another repository: each is answered 202, is not
// kept, reads nothing and logs no line.
func TestADeliveryAboutACommitNotWatchedIsDroppedOnArrival(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	if err := updateWatched(w.st, widgetsRef, time.Now(), func(r *watched) error {
		r.Drafts[1].ClosedAt = time.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gadgets := map[string]any{"id": gadgetsID, "full_name": "acme/gadgets"}
	for i, d := range []struct {
		event string
		body  map[string]any
	}{
		{"check_suite", map[string]any{"action": "completed", "check_suite": map[string]any{"head_sha": sha(9)}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}},
		{"status", map[string]any{"sha": sha(9), "state": "failure", "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}},
		{"check_suite", map[string]any{"action": "completed", "check_suite": map[string]any{"head_sha": sha(5)}, "installation": map[string]any{"id": 42}, "repository": gadgets}},
		{"check_run", map[string]any{"action": "created", "check_run": map[string]any{"head_sha": sha(9), "status": "queued"}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}},
	} {
		guid := guidOf(100 + i)
		b, _ := json.Marshal(d.body)
		if rec := post(w.mux, d.event, guid, string(b), sign(string(b))); rec.Code != http.StatusAccepted {
			t.Errorf("%s: status %d", d.event, rec.Code)
		}
		if _, err := w.st.Lookup(guid); err == nil {
			t.Errorf("%s %s is kept", d.event, guid)
		}
		if strings.Contains(w.log.String(), guid) {
			t.Errorf("%s %s is logged: %s", d.event, guid, w.log.String())
		}
	}
	if n := w.ghRequests("/repos/") + w.ghRequests("access_tokens"); n != 0 {
		t.Errorf("%d requests to GitHub", n)
	}
}

// TestTheChecksOfANewHeadAreReadBeforeItsSynchronize delivers check_suite completed
// for sha(7), the new head of the watched pull request 1 on its branch, before serve
// knows the head, and a status for sha(8) on another branch: both are kept. The suite
// reads the pull request, whose head is sha(7), and its failed checks; the status reads
// nothing.
func TestTheChecksOfANewHeadAreReadBeforeItsSynchronize(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.setPull(1, func(p *ghPullRec) { p.sha = sha(7) })
	w.fake(func(f *watchFake) { f.runs[sha(7)] = []map[string]any{failedRun("lint")} })
	branch := watchedDraftOf(t, w.st, widgetsRef, 1).HeadBranch
	w.deliverDone(t, "status", guidOf(1), map[string]any{"sha": sha(8), "state": "failure", "branches": []any{map[string]any{"name": "other"}}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	if n := w.ghRequests("/repos/") + w.ghRequests("access_tokens"); n != 0 {
		t.Errorf("%d requests to GitHub for another branch", n)
	}
	w.deliverDone(t, "check_suite", guidOf(2), map[string]any{"action": "completed", "check_suite": map[string]any{"head_sha": sha(7), "head_branch": branch}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.checks_failed open "+sha(7)+": 1 check failed on the pull request: lint." {
		t.Errorf("event %q", brief(got[0]))
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 1); d.HeadSHA != sha(7) {
		t.Errorf("head %s", d.HeadSHA)
	}
}

// TestACheckSuiteOrAStatusOfAWatchedCommitRecomputesItsChecks: check_suite completed on
// the head of a watched pull request opens its checks_failed; requested is not kept; a
// status on the tip of its base branch opens the base's base_failed.
func TestACheckSuiteOrAStatusOfAWatchedCommitRecomputesItsChecks(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	err := updateWatched(w.st, widgetsRef, time.Now(), func(r *watched) error {
		r.Bases["main"] = &watchedBase{Tip: sha(6)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	w.fake(func(f *watchFake) {
		f.runs[sha(5)] = []map[string]any{failedRun("lint")}
		f.statuses[sha(6)] = []map[string]any{{"context": "deploy", "state": "error"}}
	})
	suite := func(action, head string) map[string]any {
		return map[string]any{"action": action, "check_suite": map[string]any{"head_sha": head}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}
	}
	b, _ := json.Marshal(suite("requested", sha(5)))
	if rec := post(w.mux, "check_suite", guidOf(1), string(b), sign(string(b))); rec.Code != http.StatusAccepted || state(w.st, guidOf(1)) != "" {
		t.Errorf("requested: %d %q", rec.Code, state(w.st, guidOf(1)))
	}
	w.deliverDone(t, "check_suite", guidOf(2), suite("completed", sha(5)))
	got := w.eventsSent(t, 1)
	if brief(got[0]) != "change.checks_failed open "+sha(5)+": 1 check failed on the pull request: lint." {
		t.Errorf("event %q", brief(got[0]))
	}
	w.deliverDone(t, "status", guidOf(3), map[string]any{"sha": sha(6), "state": "error", "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	got = w.eventsSent(t, 2)
	if brief(got[1]) != "change.base_failed open "+sha(6)+": Checks fail on main at 0000000." || got[1].CollectionRef != widgetsRef || got[1].ChangeRequestID != "" {
		t.Errorf("event %+v", got[1])
	}
}

// TestTheChecksOfAnOldTipDoNotTakeTheBaseTipBack delivers a status on sha(6), the tip
// of main, whose checks fail: while serve reads them, a read applies main's new tip,
// sha(9). The record keeps sha(9), and the failure of sha(6) opens nothing.
func TestTheChecksOfAnOldTipDoNotTakeTheBaseTipBack(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	err := updateWatched(w.st, widgetsRef, time.Now(), func(r *watched) error {
		r.Bases["main"] = &watchedBase{Tip: sha(6)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	w.fake(func(f *watchFake) { f.runs[sha(6)] = []map[string]any{failedRun("build")} })
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.answered = func(f *fakeGitHub, request string, _ []byte) {
			if !strings.HasPrefix(request, "GET /repos/acme/widgets/commits/"+sha(6)+"/check-runs") {
				return
			}
			f.answered = nil
			if err := w.adapter.events.applyWatch(widgetsRef, watchReads{Bases: map[string]baseReads{"main": {Tip: sha(9)}}}); err != nil {
				t.Error(err)
			}
		}
	})
	w.deliverDone(t, "status", guidOf(1), map[string]any{"sha": sha(6), "state": "failure", "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	rec, err := loadWatched(w.st, widgetsRef)
	if err != nil {
		t.Fatal(err)
	}
	if b := rec.Bases["main"]; b.Tip != sha(9) || len(b.Open) != 0 {
		t.Errorf("the base %+v", b)
	}
	if got, _, err := w.adapter.events.waiting(); err != nil || len(got) != 0 || len(w.workItemEvents(t)) != 0 {
		t.Errorf("events for the old tip: %v, %v", eventsOf(got), err)
	}
}

// TestAPushToABaseRechecksEachPullRequestIntoIt pushes sha(8) to main, the base of two
// watched pull requests: the first is 3 commits behind it, the second conflicts, and
// the build fails on sha(8). Each pull request is read, with its compare against
// sha(8), and no head's checks; then three events open. A push of another branch reads
// nothing.
func TestAPushToABaseRechecksEachPullRequestIntoIt(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.watchPull(t, 2, sha(7), "main", isFalse)
	w.fake(func(f *watchFake) {
		f.behind[sha(8)+"..."+sha(5)] = 3
		f.runs[sha(8)] = []map[string]any{failedRun("build")}
	})
	push := func(ref, after string) map[string]any {
		return map[string]any{"ref": ref, "after": after, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}
	}
	w.deliverDone(t, "push", guidOf(1), push("refs/heads/main", sha(8)))
	got := w.eventsSent(t, 3)
	want := []string{
		"change.base_failed open " + sha(8) + ": Checks fail on main at 0000000.",
		"change.conflicted open " + sha(7) + "/" + sha(8) + ": The pull request has merge conflicts with main.",
		"change.out_of_date open " + sha(5) + "/" + sha(8) + ": The pull request is 3 commits behind main.",
	}
	if !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	for _, read := range []string{"/pulls/1", "/pulls/2", "/compare/" + sha(8) + "..." + sha(5), "/compare/" + sha(8) + "..." + sha(7)} {
		if w.ghRequests(read) != 1 {
			t.Errorf("%s read %d times", read, w.ghRequests(read))
		}
	}
	if n := w.ghRequests("/commits/"+sha(5)) + w.ghRequests("/commits/"+sha(7)) + w.ghRequests("/git/ref/"); n != 0 {
		t.Errorf("%d reads of the heads' checks or the tip", n)
	}
	before := w.ghRequests("")
	w.deliverDone(t, "push", guidOf(2), push("refs/heads/feature", sha(9)))
	if n := w.ghRequests(""); n != before {
		t.Errorf("a push of another branch made %d requests", n-before)
	}
}

// TestALatePushDoesNotTakeTheBaseTipBack pushes main, the base of a watched pull request,
// to sha(9) while the record has no tip for it: sha(9) is the tip, not read. A push
// delivered late, from sha(7) to sha(8), does not match that tip: the tip is read,
// sha(9) on GitHub, and stays, and the pull request is not compared with sha(8). A push
// from sha(9) to sha(10) makes sha(10) the tip, not read.
func TestALatePushDoesNotTakeTheBaseTipBack(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(9) })
	push := func(before, after string) map[string]any {
		return map[string]any{"ref": "refs/heads/main", "before": before, "after": after, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}
	}
	tip := func() string {
		t.Helper()
		r, err := loadWatched(w.st, widgetsRef)
		if err != nil || r.Bases["main"] == nil {
			t.Fatalf("main is not watched: %v", err)
		}
		return r.Bases["main"].Tip
	}
	w.deliverDone(t, "push", guidOf(1), push(sha(4), sha(9)))
	if got, reads := tip(), w.ghRequests("/git/ref/"); got != sha(9) || reads != 0 {
		t.Fatalf("tip %s after %d reads of it", got, reads)
	}
	w.deliverDone(t, "push", guidOf(2), push(sha(7), sha(8)))
	if got, reads := tip(), w.ghRequests("/git/ref/heads/main"); got != sha(9) || reads != 1 {
		t.Errorf("a late push: tip %s after %d reads of it", got, reads)
	}
	if n := w.ghRequests("/compare/"+sha(8)) + w.ghRequests("/commits/"+sha(8)); n != 0 {
		t.Errorf("%d reads against the late push's commit", n)
	}
	w.deliverDone(t, "push", guidOf(3), push(sha(9), sha(10)))
	if got, reads := tip(), w.ghRequests("/git/ref/"); got != sha(10) || reads != 1 {
		t.Errorf("a push from the tip: tip %s after %d reads of it", got, reads)
	}
}

// TestCommentsOnAWatchedPullRequestAreSentFromTheDelivery delivers comments and reviews:
// a comment in the pull request's conversation, a review with a body, an approval with
// none, and a review comment each send one change.review_commented, read from the
// delivery alone; an empty commented review, edits, deletions, and a comment on a pull
// request serve does not watch send nothing. A comment on an issue goes to Qory Apiary
// as it did.
func TestCommentsOnAWatchedPullRequestAreSentFromTheDelivery(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	dana := map[string]any{"login": "dana", "type": "User"}
	on := func(number int, body map[string]any) map[string]any {
		body["installation"], body["repository"] = map[string]any{"id": 42}, widgetsRepo()
		if _, ok := body["issue"]; !ok {
			body["pull_request"] = map[string]any{"number": number}
		}
		return body
	}
	onPull := func(action string, number int, comment map[string]any) map[string]any {
		return on(number, map[string]any{"action": action, "issue": map[string]any{"number": number, "pull_request": map[string]any{"url": "https://api.github.com/repos/acme/widgets/pulls/1"}}, "comment": comment})
	}
	issueComment := map[string]any{"node_id": "IC_1", "user": dana, "body": "Please rename it.", "html_url": "https://github.com/acme/widgets/pull/1#issuecomment-1", "created_at": "2026-12-01T09:00:00Z"}
	review := func(node, state string, body any) map[string]any {
		return map[string]any{"node_id": node, "user": dana, "body": body, "state": state, "html_url": "https://github.com/acme/widgets/pull/1#pullrequestreview-" + node, "submitted_at": "2026-12-01T09:01:00Z"}
	}
	lineComment := map[string]any{"node_id": "PRRC_1", "user": dana, "body": "Off by one.", "html_url": "https://github.com/acme/widgets/pull/1#discussion_r1", "created_at": "2026-12-01T09:02:00Z"}
	deliveries := []struct {
		event string
		body  map[string]any
	}{
		{"issue_comment", onPull("created", 1, issueComment)},
		{"issue_comment", onPull("edited", 1, issueComment)},
		{"issue_comment", onPull("created", 2, map[string]any{"node_id": "IC_2", "user": dana, "body": "Elsewhere.", "html_url": "https://github.com/acme/widgets/pull/2#issuecomment-2", "created_at": "2026-12-01T09:00:00Z"})},
		{"pull_request_review", on(1, map[string]any{"action": "submitted", "review": review("PRR_1", "commented", "Looks good.")})},
		{"pull_request_review", on(1, map[string]any{"action": "submitted", "review": review("PRR_2", "approved", nil)})},
		{"pull_request_review", on(1, map[string]any{"action": "submitted", "review": review("PRR_3", "commented", nil)})},
		{"pull_request_review", on(1, map[string]any{"action": "edited", "review": review("PRR_1", "commented", "Looks fine.")})},
		{"pull_request_review_comment", on(1, map[string]any{"action": "created", "comment": lineComment})},
		{"pull_request_review_comment", on(1, map[string]any{"action": "deleted", "comment": lineComment})},
	}
	for i, d := range deliveries {
		w.deliverDone(t, d.event, guidOf(i+1), d.body)
	}
	got := w.eventsSent(t, 4)
	type sent struct{ key, summary, author, text, url string }
	var have []sent
	for _, e := range got {
		if e.Kind != contracts.EventChangeReviewCommented || e.State != contracts.EventOpen || e.Comment == nil || e.ChangeRequestID != testChangeID {
			t.Fatalf("event %+v", e)
		}
		have = append(have, sent{e.Key, e.Summary, e.Comment.AuthorName, e.Comment.Text, e.Comment.URL})
	}
	slices.SortFunc(have, func(a, b sent) int { return strings.Compare(a.key, b.key) })
	want := []sent{
		{"IC_1", "dana commented on the pull request.", "dana", "Please rename it.", "https://github.com/acme/widgets/pull/1#issuecomment-1"},
		{"PRRC_1", "dana commented on the pull request.", "dana", "Off by one.", "https://github.com/acme/widgets/pull/1#discussion_r1"},
		{"PRR_1", "dana commented on the pull request.", "dana", "Looks good.", "https://github.com/acme/widgets/pull/1#pullrequestreview-PRR_1"},
		{"PRR_2", "dana approved the pull request.", "dana", "", "https://github.com/acme/widgets/pull/1#pullrequestreview-PRR_2"},
	}
	if !slices.Equal(have, want) {
		t.Errorf("sent %+v, want %+v", have, want)
	}
	if n := w.ghRequests("/repos/") + w.ghRequests("access_tokens"); n != 0 {
		t.Errorf("%d requests to GitHub", n)
	}
	if n := len(w.apiary.sent(routeComments)); n != 0 {
		t.Errorf("%d comments requests for the pull request's comments", n)
	}
	ev := issueEvent(42, "acme/widgets", "created")
	ev["comment"] = map[string]any{"id": 5, "node_id": "IC_5", "html_url": "https://github.com/acme/widgets/issues/1#issuecomment-5", "body": "Same here.", "user": map[string]any{"login": "bob", "type": "User"}, "created_at": "2026-01-04T00:00:00Z", "updated_at": "2026-01-04T00:00:00Z"}
	w.deliverDone(t, "issue_comment", guidOf(50), ev)
	if sent := w.apiary.sent(routeComments); len(sent) != 1 || sent[0].body["item_ref"] != itemOf("acme/widgets", 1) {
		t.Errorf("the issue's comment: %v", sent)
	}
	if n := len(w.workItemEvents(t)); n != 4 {
		t.Errorf("%d work item events after the issue's comment", n)
	}
	for _, text := range []string{"Please rename it.", "Looks good.", "Off by one."} {
		if strings.Contains(w.log.String(), text) {
			t.Errorf("the log holds %q", text)
		}
	}
}

// TestAMergeableNotComputedIsReadAgainSoon delivers synchronize for a pull request whose
// mergeable GitHub has not computed: the delivery is done at once, and once GitHub
// computes it as false, a read made by the timer sends the conflict and the reads
// stop.
func TestAMergeableNotComputedIsReadAgainSoon(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", nil)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	// GitHub computes mergeable once it answered the first read: the delivery reads
	// null, so the conflict comes from a read made by the timer.
	w.gh.mu.Lock()
	w.gh.answered = func(f *fakeGitHub, request string, _ []byte) {
		if request == "GET /repos/acme/widgets/pulls/1" {
			for _, p := range f.pulls {
				p.mergeable = isFalse
			}
		}
	}
	w.gh.mu.Unlock()
	w.deliverDone(t, "pull_request", guid1, pullEvent("synchronize", 1))
	got := w.eventsSent(t, 1)
	if brief(got[0]) != "change.conflicted open "+sha(5)+"/"+sha(6)+": The pull request has merge conflicts with main." {
		t.Errorf("event %q", brief(got[0]))
	}
	eventually(t, "the reads again stop", func() bool {
		w.adapter.rechecks.mu.Lock()
		defer w.adapter.rechecks.mu.Unlock()
		return len(w.adapter.rechecks.running) == 0
	})
	reads := w.ghRequests("/pulls/1")
	time.Sleep(100 * time.Millisecond)
	if n := w.ghRequests("/pulls/1"); n != reads || n < 2 {
		t.Errorf("the pull request was read %d times, then %d", reads, n)
	}
}

// TestAMergeableStillNotComputedIsAskedAgain delivers synchronize for a pull request
// whose mergeable GitHub computes only after the fifth read: the reads go on past the
// list, every 20 ms, until one finds the conflict, and then stop.
func TestAMergeableStillNotComputedIsAskedAgain(t *testing.T) {
	w := newWatchWired(t)
	w.adapter.rechecks.at = []time.Duration{20 * time.Millisecond}
	w.adapter.rechecks.every = 20 * time.Millisecond
	w.watchPull(t, 1, sha(5), "main", nil)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	reads := 0
	w.gh.mu.Lock()
	w.gh.answered = func(f *fakeGitHub, request string, _ []byte) {
		if request == "GET /repos/acme/widgets/pulls/1" {
			if reads++; reads == 5 {
				for _, p := range f.pulls {
					p.mergeable = isFalse
				}
			}
		}
	}
	w.gh.mu.Unlock()
	w.deliverDone(t, "pull_request", guid1, pullEvent("synchronize", 1))
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.conflicted open "+sha(5)+"/"+sha(6)+": The pull request has merge conflicts with main." {
		t.Errorf("event %q", brief(got[0]))
	}
	eventually(t, "the reads again stop", func() bool {
		w.adapter.rechecks.mu.Lock()
		defer w.adapter.rechecks.mu.Unlock()
		return len(w.adapter.rechecks.running) == 0
	})
	n := w.ghRequests("GET /repos/acme/widgets/pulls/1")
	time.Sleep(100 * time.Millisecond)
	if again := w.ghRequests("GET /repos/acme/widgets/pulls/1"); again != n || n != 6 {
		t.Errorf("the pull request was read %d times, then %d", n, again)
	}
}

// TestAPullRequestIsReadAsItOpens applies a change request whose pull request GitHub
// opens with a merge conflict: serve reads it at once, beside the feed, and sends the
// conflict.
func TestAPullRequestIsReadAsItOpens(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.gh.mu.Lock()
	w.gh.pullHead = sha(5)
	w.gh.answered = func(f *fakeGitHub, request string, _ []byte) {
		if strings.HasPrefix(request, "POST /repos/acme/widgets/pulls") {
			for _, p := range f.pulls {
				p.mergeable = isFalse
			}
		}
	}
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.apiary.add(changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft)))
	w.stepOK(t)
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.conflicted open "+sha(5)+"/"+sha(6)+": The pull request has merge conflicts with main." {
		t.Errorf("event %q", brief(got[0]))
	}
}

// TestARecheckThatBeganBeforeADeliverysReadIsNotApplied delivers synchronize for a pull
// request whose mergeable GitHub has not computed, at the head sha(5). GitHub answers
// the timer's read of it, then the pull request moves to sha(7), which conflicts and
// whose build failed, and a delivery's read of sha(7) is applied before the timer's
// read ends. The timer's read, which began first, does not take the record back to
// sha(5): only the conflict and the failed checks of sha(7) are sent, and the record
// keeps sha(7). The delivery's read is applied as the handler applies it, since a read
// of GitHub would wait for the timer's, which holds the installation's turn. The timer
// reads once.
func TestARecheckThatBeganBeforeADeliverysReadIsNotApplied(t *testing.T) {
	w := newWatchWired(t)
	w.adapter.rechecks.at = []time.Duration{20 * time.Millisecond}
	w.watchPull(t, 1, sha(5), "main", nil)
	w.fake(func(f *watchFake) {
		f.tips["main"] = sha(6)
		f.runs[sha(7)] = []map[string]any{failedRun("build")}
	})
	repo := watchRepo{installation: 42, id: widgetsID, ref: widgetsRef, repo: github.Repository{Owner: "acme", Name: "widgets"}}
	reads := 0
	w.gh.mu.Lock()
	w.gh.answered = func(f *fakeGitHub, request string, _ []byte) {
		if request != "GET /repos/acme/widgets/pulls/1" {
			return
		}
		if reads++; reads != 2 {
			return
		}
		for _, p := range f.pulls {
			p.sha, p.mergeable = sha(7), isFalse
		}
		newer := watchReads{
			Pulls: map[int]pullReads{1: {Pull: &github.PullRead{Number: 1, State: "open", Draft: true, Mergeable: isFalse, HeadSHA: sha(7), HeadRef: testBranch + "-1", BaseRef: "main"}, Behind: ptr(0), Checks: failedChecks("build")}},
			Bases: map[string]baseReads{"main": {Tip: sha(6), Checks: checksIn(github.ChecksNone)}},
			At:    w.adapter.clock(),
		}
		if err := w.adapter.applyRead(context.Background(), repo, newer); err != nil {
			t.Error(err)
		}
	}
	w.gh.mu.Unlock()
	w.deliverDone(t, "pull_request", guid1, pullEvent("synchronize", 1))
	eventually(t, "the reads again stop", func() bool {
		w.adapter.rechecks.mu.Lock()
		defer w.adapter.rechecks.mu.Unlock()
		return len(w.adapter.rechecks.running) == 0
	})
	got := w.eventsSent(t, 2)
	want := []string{
		"change.checks_failed open " + sha(7) + ": 1 check failed on the pull request: build.",
		"change.conflicted open " + sha(7) + "/" + sha(6) + ": The pull request has merge conflicts with main.",
	}
	if !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 1); d.HeadSHA != sha(7) {
		t.Errorf("the record's head %s", d.HeadSHA)
	}
}

// TestAPullRequestIsWatchedByTheHeadGitHubReturnsWhenItOpens applies a change request
// whose pull request GitHub opens with its head at sha(5): the record has that head at
// once, so a delivery about it is kept.
func TestAPullRequestIsWatchedByTheHeadGitHubReturnsWhenItOpens(t *testing.T) {
	w := newChangeWired(t)
	w.gh.mu.Lock()
	w.gh.pullHead = sha(5)
	w.gh.mu.Unlock()
	w.apiary.add(changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft)))
	w.stepOK(t)
	if d := watchedDraftOf(t, w.st, widgetsRef, 1); d == nil || d.HeadSHA != sha(5) {
		t.Fatalf("the record: %+v", d)
	}
	if !watchedSha(w.st, widgetsRef, sha(5)) || !w.adapter.wanted("status", []byte(`{"sha":"`+sha(5)+`","repository":{"id":`+widgetsRef+`}}`)) {
		t.Error("a delivery about the head is not kept")
	}
}

// TestAPushWhoseWatchReadFailsStillReadsTheEnvironment pushes to main, the default
// branch and the base of a watched pull request, while GitHub answers the read of that
// pull request 502: the environment definition is still read and sent, and the
// delivery fails after its tries, so nothing is queued.
func TestAPushWhoseWatchReadFailsStillReadsTheEnvironment(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	keepEnvironment(w.st, widgetsRef, envBefore)
	keepDefault(w.st, widgetsRef, "main")
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.gh.mu.Lock()
	w.gh.envs = map[int64]string{widgetsID: envAfter}
	w.gh.pullFail = func(method, path string) (int, string) {
		if path == "/repos/acme/widgets/pulls/1" {
			return 502, `{"message":"Bad Gateway"}`
		}
		return 0, ""
	}
	w.gh.mu.Unlock()
	w.deliver(t, "push", guid1, pushEvent(42, "acme/widgets", "refs/heads/main", false))
	if s := state(w.st, guid1); s != store.Failed {
		t.Errorf("the push is %s", s)
	}
	if got := w.sentEnvironments(); got[widgetsRef] != envAfter {
		t.Errorf("sent %v", got)
	}
	if got, _, _ := w.adapter.events.waiting(); len(got) != 0 || len(w.workItemEvents(t)) != 0 {
		t.Errorf("events: %v", got)
	}
}

// TestServeDropsADeliveryAboutACommitItDoesNotWatch posts to a running serve a
// check_suite about a commit no record watches, which is answered 202 and logged
// nowhere, and a pull_request of an installation that is not linked, which the
// adapter's receiver logs as not linked.
func TestServeDropsADeliveryAboutACommitItDoesNotWatch(t *testing.T) {
	s, _ := checkSettings(t, newAppGitHub(t), nil)
	addr, log, stop := runWith(t, s, Options{feedSleep: shortSleep})
	defer stop()
	for i, d := range []struct{ event, body string }{
		{"check_suite", `{"action":"completed","check_suite":{"head_sha":"` + sha(9) + `"},"installation":{"id":42},"repository":{"id":` + widgetsRef + `,"full_name":"acme/widgets"}}`},
		{"pull_request", `{"action":"opened","number":1,"installation":{"id":42},"repository":{"id":` + widgetsRef + `,"full_name":"acme/widgets"}}`},
	} {
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+WebhookPath, strings.NewReader(d.body))
		req.Header.Set("X-GitHub-Event", d.event)
		req.Header.Set("X-GitHub-Delivery", guidOf(i+1))
		req.Header.Set("X-Hub-Signature-256", sign(d.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Errorf("%s: status %d", d.event, resp.StatusCode)
		}
	}
	eventually(t, "the pull_request logged", func() bool {
		return strings.Contains(log.String(), `"guid":"`+guidOf(2)+`","outcome":"not_linked"`)
	})
	if strings.Contains(log.String(), guidOf(1)) {
		t.Errorf("the check_suite is logged: %s", log.String())
	}
}

// TestReadyForReviewAndConvertedToDraftSendHandedOver delivers ready_for_review for the
// watched draft pull request 1, which GitHub now has ready at sha(5): change.handed_over
// opens with that head. A push of sha(7) keeps the key; converted_to_draft clears it.
func TestReadyForReviewAndConvertedToDraftSendHandedOver(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.setPull(1, func(p *ghPullRec) { p.draft = false })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("ready_for_review", 1))
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.handed_over open "+sha(5)+": The pull request is ready for review." {
		t.Errorf("event %q", brief(got[0]))
	}
	eventually(t, "the open kept", func() bool { return len(watchedDraftOf(t, w.st, widgetsRef, 1).Open) == 1 })
	w.setPull(1, func(p *ghPullRec) { p.sha = sha(7) })
	w.deliverDone(t, "pull_request", guidOf(2), pullEvent("synchronize", 1))
	w.setPull(1, func(p *ghPullRec) { p.draft = true })
	w.deliverDone(t, "pull_request", guidOf(3), pullEvent("converted_to_draft", 1))
	if got := w.eventsSent(t, 2); brief(got[1]) != "change.handed_over cleared "+sha(5)+": The pull request was converted to a draft." {
		t.Errorf("event %q", brief(got[1]))
	}
}

// TestACheckRunCreatedOnAWatchedHeadSendsChecksRunning delivers check_run created for
// the head of the watched pull request 1, whose build is in progress: it is kept, reads
// the checks and opens change.checks_running. check_run completed is not kept. A second
// check_run created reads nothing, since change.checks_running is open for the head.
// Once the build fails, check_suite completed opens change.checks_failed and clears
// change.checks_running.
func TestACheckRunCreatedOnAWatchedHeadSendsChecksRunning(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.fake(func(f *watchFake) {
		f.runs[sha(5)] = []map[string]any{{"name": "build", "status": "in_progress", "conclusion": nil}}
	})
	run := func(action string) map[string]any {
		return map[string]any{"action": action, "check_run": map[string]any{"head_sha": sha(5), "status": "queued", "check_suite": map[string]any{"head_branch": "x"}}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}
	}
	b, _ := json.Marshal(run("completed"))
	if rec := post(w.mux, "check_run", guidOf(1), string(b), sign(string(b))); rec.Code != http.StatusAccepted || state(w.st, guidOf(1)) != "" {
		t.Errorf("completed: %d %q", rec.Code, state(w.st, guidOf(1)))
	}
	w.deliverDone(t, "check_run", guidOf(2), run("created"))
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.checks_running open "+sha(5)+": Checks are running on the pull request." {
		t.Errorf("event %q", brief(got[0]))
	}
	eventually(t, "the open kept", func() bool { return len(watchedDraftOf(t, w.st, widgetsRef, 1).Open) == 1 })
	before := w.ghRequests("/repos/")
	w.deliverDone(t, "check_run", guidOf(4), run("created"))
	if n := w.ghRequests("/repos/") - before; n != 0 {
		t.Errorf("a second check run read GitHub %d times", n)
	}
	w.fake(func(f *watchFake) { f.runs[sha(5)] = []map[string]any{failedRun("build")} })
	w.deliverDone(t, "check_suite", guidOf(3), map[string]any{"action": "completed", "check_suite": map[string]any{"head_sha": sha(5)}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	want := []string{
		"change.checks_failed open " + sha(5) + ": 1 check failed on the pull request: build.",
		"change.checks_running cleared " + sha(5) + ": The checks on the pull request finished.",
	}
	if got := w.eventsSent(t, 3)[1:]; !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
}

// TestACheckRunCreatedClearsChecksPassed delivers check_run created for a head whose
// change.checks_passed is open, beside a change.checks_running that never cleared: the
// checks are read, and change.checks_passed is cleared.
func TestACheckRunCreatedClearsChecksPassed(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	if err := updateWatched(w.st, widgetsRef, time.Now(), func(r *watched) error {
		r.Drafts[1].Open = map[string][]string{passedKind: {sha(5)}, runningKind: {sha(5)}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w.fake(func(f *watchFake) {
		f.runs[sha(5)] = []map[string]any{{"name": "build", "status": "queued", "conclusion": nil}}
	})
	w.deliverDone(t, "check_run", guidOf(1), map[string]any{"action": "created", "check_run": map[string]any{"head_sha": sha(5), "check_suite": map[string]any{"head_branch": "x"}}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.checks_passed cleared "+sha(5)+": Checks are running on the pull request." {
		t.Errorf("event %q", brief(got[0]))
	}
}

// TestACheckRunCreatedMakesTheChecksReadBeforeItStale: a read that began between two jobs,
// when every check run had ended, is applied after the check_run created of the next job,
// which reads nothing. change.checks_running stays open and change.checks_passed is not
// sent, while the conflict that the same read has is.
func TestACheckRunCreatedMakesTheChecksReadBeforeItStale(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.fake(func(f *watchFake) {
		f.runs[sha(5)] = []map[string]any{{"name": "build", "status": "in_progress", "conclusion": nil}}
	})
	created := map[string]any{"action": "created", "check_run": map[string]any{"head_sha": sha(5), "check_suite": map[string]any{"head_branch": "x"}}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()}
	w.deliverDone(t, "check_run", guidOf(1), created)
	w.eventsSent(t, 1)
	pull := &github.PullRead{Number: 1, State: "open", Draft: true, Mergeable: isFalse, HeadSHA: sha(5), BaseRef: "main"}
	between := watchReads{At: w.adapter.clock(), Pulls: map[int]pullReads{1: {Pull: pull, Checks: passedChecks("build")}}, Bases: map[string]baseReads{"main": {Tip: sha(6)}}}
	w.deliverDone(t, "check_run", guidOf(2), created)
	if err := w.adapter.events.applyWatch(widgetsRef, between); err != nil {
		t.Fatal(err)
	}
	if got := w.eventsSent(t, 2); got[0].Kind != runningKind || got[1].Kind != conflictedKind {
		t.Errorf("events %q", briefs(got))
	}
}

// TestACheckRunCreatedOnABaseTipReadsNothing delivers check_run created for the tip of
// the base branch of the watched pull request 1: a run that starts cannot fail the base,
// so it reads nothing on GitHub and sends nothing.
func TestACheckRunCreatedOnABaseTipReadsNothing(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	if err := updateWatched(w.st, widgetsRef, time.Now(), func(r *watched) error {
		r.Bases["main"] = &watchedBase{Tip: sha(6)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w.deliverDone(t, "check_run", guidOf(1), map[string]any{"action": "created", "check_run": map[string]any{"head_sha": sha(6), "check_suite": map[string]any{"head_branch": "main"}}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	if n := w.ghRequests("/repos/") + w.ghRequests("access_tokens"); n != 0 {
		t.Errorf("%d requests to GitHub", n)
	}
	if got, _, _ := w.adapter.events.waiting(); len(got) != 0 || len(w.workItemEvents(t)) != 0 {
		t.Errorf("events: %v", got)
	}
}
