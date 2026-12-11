package serve

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qoryai/qory-github"

	"github.com/qoryai/integrations/contracts"
)

// personPull is dana's pull request 3 of acme/widgets from the branch
// shop-12-delivery-date into main, at sha(30), which conflicts with main: it closes the
// issue 12, links a ticket in its text and has two commits.
func personPull() *ghPullRec {
	return &ghPullRec{
		repo: "acme/widgets", head: "shop-12-delivery-date", base: "main", number: 3, sha: sha(30), mergeable: isFalse,
		author: "dana", title: "Delivery date on the order page", body: "For [SHOP-12](https://tracker.example.com/browse/SHOP-12).",
		closing: []string{"https://github.com/acme/widgets/issues/12"},
		commits: []string{"Show the delivery date on the order page", "Add a test for the delivery date\n\nMore."},
	}
}

// changesSeen are the bodies of POST /v1/changes-seen the fake Qory Apiary took.
func (w *wired) changesSeen(t *testing.T) []contracts.ChangesSeen {
	t.Helper()
	var out []contracts.ChangesSeen
	for _, r := range w.apiary.sent(routeChangesSeen) {
		var c contracts.ChangesSeen
		if err := json.Unmarshal(r.raw, &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// TestAPersonsPullRequestOpenedIsSentAndWatched delivers opened for dana's pull request
// in a linked repository: changes seen has it, with its closing issue, the address in
// its text, its branch and its commit subjects newest first, its branch as write_path
// and main as base_ref, its author, time and text; the record watches it with
// no change_request_id, and its conflict is sent under change_ref, not under a
// change_request_id, and it is handed over, since it is no draft.
func TestAPersonsPullRequestOpenedIsSentAndWatched(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	seen := w.changesSeen(t)
	if len(seen) != 1 || seen[0].Listing != nil || seen[0].CollectionRef != widgetsRef || len(seen[0].Changes) != 1 {
		t.Fatalf("changes seen %+v", seen)
	}
	want := contracts.SeenChange{
		Ref: "#3", URL: "https://github.com/acme/widgets/pull/3", ChangeKind: "pull-request", Title: "Delivery date on the order page",
		Links: []string{"https://github.com/acme/widgets/issues/12"}, URLs: []string{"https://tracker.example.com/browse/SHOP-12"},
		Texts:     []string{"shop-12-delivery-date", "Add a test for the delivery date", "Show the delivery date on the order page"},
		WritePath: "shop-12-delivery-date", BaseRef: "main",
		AuthorName: "dana", CreatedAt: "2026-12-08T08:30:00Z",
		Body: "For [SHOP-12](https://tracker.example.com/browse/SHOP-12).", BodyFormat: "markdown",
	}
	if got, _ := json.Marshal(seen[0].Changes[0]); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("change\n got %s\nwant %s", got, must(json.Marshal(want)))
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.byRun() || d.HeadBranch != "shop-12-delivery-date" || d.BaseBranch != "main" || d.HeadSHA != sha(30) {
		t.Errorf("the record %+v", d)
	}
	got := w.eventsSent(t, 2)
	if want := []string{
		"change.conflicted open " + sha(30) + "/" + sha(6) + ": The pull request has merge conflicts with main.",
		"change.handed_over open " + sha(30) + ": The pull request is ready for review.",
	}; !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	for _, e := range got {
		if e.ChangeRef == nil || *e.ChangeRef != (contracts.EventChangeRef{Collection: widgetsRef, Ref: "#3"}) || e.ChangeRequestID != "" || e.Target != nil {
			t.Errorf("the event's subject %+v", e)
		}
	}
	if w.ghRequests("/statuses") != 0 || w.ghRequests("/commits/"+sha(6)+"/") != 0 {
		t.Error("the checks of main are read, which only people's pull requests go into")
	}
}

// TestAPersonsPullRequestFromAForkHasNoWritePath delivers opened for dana's pull request
// from a fork, whose branch has the same name as a branch of the repository: changes
// seen has it with no write_path and with main as base_ref, and the record watches it
// with no head branch.
func TestAPersonsPullRequestFromAForkHasNoWritePath(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	p := personPull()
	p.headRepo = "dana/widgets"
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, p)
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	seen := w.changesSeen(t)
	if len(seen) != 1 || len(seen[0].Changes) != 1 || seen[0].Changes[0].WritePath != "" || seen[0].Changes[0].BaseRef != "main" || seen[0].Changes[0].Texts[0] != "shop-12-delivery-date" {
		t.Fatalf("changes seen %+v", seen)
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.byRun() || d.HeadBranch != "" || d.BaseBranch != "main" {
		t.Errorf("the record %+v", d)
	}
}

// TestThePullRequestOfTheAppIsSentAndNotWatchedAsAPersons delivers opened for a pull
// request the App's bot opened before serve recorded it: changes seen has it, and the
// record does not watch it, so its events never name it by change_ref.
func TestThePullRequestOfTheAppIsSentAndNotWatchedAsAPersons(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	p := personPull()
	p.author = ""
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, p)
	w.gh.mu.Unlock()
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	if seen := w.changesSeen(t); len(seen) != 1 {
		t.Fatalf("changes seen %+v", seen)
	}
	if rec, err := loadWatched(w.st, widgetsRef); err != nil || rec.Drafts[3] != nil {
		t.Errorf("the App's pull request is watched as a person's: %v", err)
	}
}

// TestAPullRequestOfARepositoryNotLinkedIsNotSent delivers opened, edited and
// synchronize for a repository Qory Apiary has not linked: nothing is read or sent.
func TestAPullRequestOfARepositoryNotLinkedIsNotSent(t *testing.T) {
	w := newWatchWired(t)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.mu.Unlock()
	for i, action := range []string{"opened", "edited", "synchronize"} {
		w.deliverDone(t, "pull_request", guidOf(i+1), pullEvent(action, 3))
	}
	if len(w.changesSeen(t)) != 0 || w.ghRequests("POST /graphql") != 0 {
		t.Errorf("changes seen %d, GraphQL %d", len(w.changesSeen(t)), w.ghRequests("POST /graphql"))
	}
}

// TestChangesSeenNotServedWatchesNothing has Qory Apiary answer 404 to changes seen, as
// one that does not take it yet: the delivery is done, nothing is watched, and one line
// says so for two deliveries.
func TestChangesSeenNotServedWatchesNothing(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.mu.Unlock()
	w.apiary.mu.Lock()
	w.apiary.refuse = func(route string, _ int) (int, string) {
		if route == routeChangesSeen {
			return 404, `{"error":"not_found"}`
		}
		return 0, ""
	}
	w.apiary.mu.Unlock()
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	w.deliverDone(t, "pull_request", guidOf(2), pullEvent("edited", 3))
	if rec, err := loadWatched(w.st, widgetsRef); err != nil || rec.Drafts[3] != nil {
		t.Errorf("a pull request Qory Apiary did not take is watched: %v", err)
	}
	if n := strings.Count(w.log.String(), "Qory Apiary does not take changes seen yet"); n != 1 {
		t.Errorf("%d lines: %s", n, w.log.String())
	}
}

// TestACommentOnAPersonsPullRequestIsSent delivers a comment, an approval and a review
// comment on dana's watched pull request: each sends one change.review_commented under
// change_ref, with the comment, as for a pull request of a change request. The comment
// delivered again sends nothing more, and a comment made before Qory Apiary took the
// pull request sends nothing.
func TestACommentOnAPersonsPullRequestIsSent(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	p := personPull()
	p.mergeable = isTrue
	p.draft = true
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, p)
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.byRun() {
		t.Fatalf("the record %+v", d)
	}
	after := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	old := map[string]any{"node_id": "IC_8", "user": map[string]any{"login": "erin"}, "body": "Old.", "html_url": "https://github.com/acme/widgets/pull/3#issuecomment-8", "created_at": after(-time.Hour)}
	w.deliverDone(t, "issue_comment", guidOf(6), map[string]any{"action": "created", "issue": map[string]any{"number": 3, "pull_request": map[string]any{}}, "comment": old, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	comment := map[string]any{"node_id": "IC_9", "user": map[string]any{"login": "erin"}, "body": "Nice.", "html_url": "https://github.com/acme/widgets/pull/3#issuecomment-9", "created_at": after(time.Minute)}
	w.deliverDone(t, "issue_comment", guidOf(2), map[string]any{"action": "created", "issue": map[string]any{"number": 3, "pull_request": map[string]any{}}, "comment": comment, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	review := map[string]any{"node_id": "PRR_9", "user": map[string]any{"login": "erin"}, "body": "", "state": "APPROVED", "html_url": "https://github.com/acme/widgets/pull/3#pullrequestreview-9", "submitted_at": after(2 * time.Minute)}
	w.deliverDone(t, "pull_request_review", guidOf(3), map[string]any{"action": "submitted", "review": review, "pull_request": map[string]any{"number": 3}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	line := map[string]any{"node_id": "PRRC_9", "user": map[string]any{"login": "build-bot[bot]"}, "body": "Off by one.", "html_url": "https://github.com/acme/widgets/pull/3#discussion_r9", "created_at": after(3 * time.Minute)}
	w.deliverDone(t, "pull_request_review_comment", guidOf(4), map[string]any{"action": "created", "comment": line, "pull_request": map[string]any{"number": 3}, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	var got []string
	for _, e := range w.eventsSent(t, 3) {
		if e.Kind != contracts.EventChangeReviewCommented {
			continue
		}
		if e.ChangeRef == nil || *e.ChangeRef != (contracts.EventChangeRef{Collection: widgetsRef, Ref: "#3"}) || e.ChangeRequestID != "" || e.Target != nil || e.Comment == nil {
			t.Fatalf("event %+v", e)
		}
		got = append(got, e.Key+" "+e.Summary+" "+e.Comment.AuthorName+" "+e.Comment.Text+" "+e.Comment.URL)
	}
	if want := []string{
		"IC_9 erin commented on the pull request. erin Nice. https://github.com/acme/widgets/pull/3#issuecomment-9",
		"PRR_9 erin approved the pull request. erin  https://github.com/acme/widgets/pull/3#pullrequestreview-9",
		"PRRC_9 build-bot[bot] commented on the pull request. build-bot[bot] Off by one. https://github.com/acme/widgets/pull/3#discussion_r9",
	}; !slices.Equal(got, want) {
		t.Errorf("comments %q, want %q", got, want)
	}
	w.deliverDone(t, "issue_comment", guidOf(5), map[string]any{"action": "created", "issue": map[string]any{"number": 3, "pull_request": map[string]any{}}, "comment": comment, "installation": map[string]any{"id": 42}, "repository": widgetsRepo()})
	w.eventsSent(t, 3)
}

// TestTheRoundListsTheOpenPullRequestsAndWatchesPeoples has the round list acme/widgets's
// open pull requests: a watched one a change_request entry opened, and dana's. Changes
// seen has both in one complete part, each with main as base_ref; dana's is watched
// from then on, read from the listing with no read of the pull request alone, its
// comments read as the other's are, and its conflict is sent under change_ref. A merge of dana's pull request, which the next
// listing leaves out, is read alone and sends change.accepted.
func TestTheRoundListsTheOpenPullRequestsAndWatchesPeoples(t *testing.T) {
	w, p, clock := sweeping(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.tips["main"] = sha(6)
	w.gh.mu.Unlock()
	roundAt(p, clock, 0)
	seen := w.changesSeen(t)
	if len(seen) != 1 || seen[0].Listing == nil || !seen[0].Listing.Complete || seen[0].Listing.Part != 1 || len(seen[0].Changes) != 2 || seen[0].Changes[1].Ref != "#3" || seen[0].Changes[0].BaseRef != "main" || seen[0].Changes[1].BaseRef != "main" {
		t.Fatalf("changes seen %+v", seen)
	}
	if c := seen[0].Changes[1]; c.AuthorName != "dana" || c.CreatedAt != "2026-12-08T08:30:00Z" || c.Body != personPull().body || c.BodyFormat != "markdown" {
		t.Errorf("author, time and text %+v", c)
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.byRun() {
		t.Fatalf("the record %+v", d)
	}
	got := w.eventsSent(t, 2)
	if want := []string{
		"change.conflicted open " + sha(30) + "/" + sha(6) + ": The pull request has merge conflicts with main.",
		"change.handed_over open " + sha(30) + ": The pull request is ready for review.",
	}; !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	alone := w.ghRequests("/pulls/3") - w.ghRequests("/pulls/3/")
	if alone != 0 || w.ghRequests("/issues/3/comments") != 1 || w.ghRequests("/pulls/3/reviews") != 1 || w.ghRequests("/pulls/1/reviews") != 1 {
		t.Errorf("reads of 3 alone %d, of its comments %d, of its reviews %d, of 1's reviews %d", alone, w.ghRequests("/issues/3/comments"), w.ghRequests("/pulls/3/reviews"), w.ghRequests("/pulls/1/reviews"))
	}
	w.setPull(3, func(p *ghPullRec) { p.merged, p.mergeSHA = true, sha(903) })
	roundAt(p, clock, time.Hour)
	got = w.eventsSent(t, 4)[2:]
	if want := []string{
		"change.accepted open " + sha(903) + ": The pull request was merged.",
		"change.conflicted cleared " + sha(30) + "/" + sha(6) + ": The pull request was merged.",
	}; !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	if seen := w.changesSeen(t); len(seen) != 2 || len(seen[1].Changes) != 1 || !seen[1].Listing.Complete {
		t.Errorf("changes seen %+v", seen)
	}
}

// TestWatchSeenAddsOnlyAPersonsPullRequestNotWatched adds dana's open pull request, from
// a fork with no head branch and its comments start at the second, and leaves out the App's, a closed one, and one the record
// watches as a change_request entry's.
func TestWatchSeenAddsOnlyAPersonsPullRequestNotWatched(t *testing.T) {
	w := newWatchWired(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	pulls := []github.SeenPull{
		{Pull: github.PullRead{Number: 1, State: "open", HeadSHA: sha(5), HeadRef: "topic", BaseRef: "main"}},
		{Pull: github.PullRead{Number: 2, State: "open", HeadSHA: sha(6), HeadRef: "main", BaseRef: "main"}, Fork: true},
		{Pull: github.PullRead{Number: 3, State: "open", HeadSHA: sha(7), HeadRef: "topic", BaseRef: "main"}, ByApp: true},
		{Pull: github.PullRead{Number: 4, State: "closed", HeadSHA: sha(8), HeadRef: "topic", BaseRef: "main"}},
	}
	at := time.Date(2026, 12, 8, 9, 0, 0, 500_000_000, time.UTC)
	added, err := watchSeen(w.st, at, widgetsRef, 42, pulls)
	if err != nil || !slices.Equal(added, []int{2}) {
		t.Fatalf("added %v, %v", added, err)
	}
	rec, _ := loadWatched(w.st, widgetsRef)
	if d := rec.Drafts[2]; d.byRun() || d.HeadBranch != "" || d.HeadSHA != sha(6) || d.Installation != 42 || !d.CommentsFrom.Equal(at.Truncate(time.Second)) || !rec.Drafts[1].byRun() || len(rec.Drafts) != 2 {
		t.Errorf("the record %+v", rec.Drafts)
	}
	if !watchedSha(w.st, widgetsRef, sha(6)) {
		t.Error("the head of a person's pull request is not in the index")
	}
}

// TestChangesSeenAfterA429IsReadAndSentAgain has Qory Apiary answer 429 twice with
// Retry-After 1 to dana's opened pull request: serve waits a second each time, reads the
// pull request again and sends it again, three sends in all, and watches it after the
// third is taken. A 409 collection_not_linked unlinks the collection.
func TestChangesSeenAfterA429IsReadAndSentAgain(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	var waits []time.Duration
	w.adapter.seenSleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	w.apiary.mu.Lock()
	w.apiary.retryAfter = "1"
	w.apiary.refuse = func(route string, n int) (int, string) {
		if route == routeChangesSeen && n <= 2 {
			return 429, `{"error":"rate_limited"}`
		}
		return 0, ""
	}
	w.apiary.mu.Unlock()
	asked := w.gh.seenAskedNow()
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	if n := len(w.apiary.sent(routeChangesSeen)); n != 3 || !slices.Equal(waits, []time.Duration{time.Second, time.Second}) || w.gh.seenAskedNow()-asked != 3 {
		t.Fatalf("sent %d, waits %v, reads %d", n, waits, w.gh.seenAskedNow()-asked)
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.byRun() {
		t.Errorf("the record %+v", d)
	}

	w.apiary.mu.Lock()
	w.apiary.refuse = func(route string, _ int) (int, string) {
		if route == routeChangesSeen {
			return 409, `{"error":"collection_not_linked"}`
		}
		return 0, ""
	}
	w.apiary.mu.Unlock()
	w.setPull(3, func(p *ghPullRec) { p.title = "Delivery date, edited" })
	w.deliverDone(t, "pull_request", guidOf(2), pullEvent("edited", 3))
	eventually(t, "the collection unlinked", func() bool {
		ok, err := collectionLinked(w.st, widgetsRef)
		return err == nil && !ok
	})
}

// TestAWatchedPullRequestIsReadWhenChangesSeenFails has Qory Apiary answer 503 to
// changes seen for synchronize of a pull request a change_request entry opened: the
// handler still reads the pull request and sends its conflict, and returns the error,
// so the delivery is handled again.
func TestAWatchedPullRequestIsReadWhenChangesSeenFails(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.watchPull(t, 1, sha(5), "main", isFalse)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.apiary.mu.Lock()
	w.apiary.refuse = func(route string, _ int) (int, string) {
		if route == routeChangesSeen {
			return 503, `{"error":"unavailable"}`
		}
		return 0, ""
	}
	w.apiary.mu.Unlock()
	body, _ := json.Marshal(pullEvent("synchronize", 1))
	err := w.adapter.pullRequest(context.Background(), Delivery{Event: "pull_request", Action: "synchronize", InstallationID: 42, Body: body})
	if err == nil || IsPermanent(err) {
		t.Errorf("the error %v", err)
	}
	if got := w.eventsSent(t, 1); brief(got[0]) != "change.conflicted open "+sha(5)+"/"+sha(6)+": The pull request has merge conflicts with main." {
		t.Errorf("event %q", brief(got[0]))
	}
}

// TestEachActionThatChangesAPullRequestSendsIt delivers edited, reopened and synchronize
// for dana's pull request: each sends it in changes seen, and edited, with no new
// base, reads nothing more of it once it is watched.
func TestEachActionThatChangesAPullRequestSendsIt(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("edited", 3))
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.byRun() {
		t.Fatalf("the record %+v", d)
	}
	w.eventsSent(t, 2)
	compares := w.ghRequests("/compare/")
	w.setPull(3, func(p *ghPullRec) { p.title = "Delivery date on the order and the invoice" })
	w.deliverDone(t, "pull_request", guidOf(2), pullEvent("edited", 3))
	if n := w.ghRequests("/compare/"); n != compares {
		t.Errorf("edited with no new base read the pull request's base again: %d reads, then %d", compares, n)
	}
	w.setPull(3, func(p *ghPullRec) { p.title = "Delivery date, reopened" })
	w.deliverDone(t, "pull_request", guidOf(3), pullEvent("reopened", 3))
	w.setPull(3, func(p *ghPullRec) { p.sha, p.title = sha(31), "Delivery date, new commits" })
	w.deliverDone(t, "pull_request", guidOf(4), pullEvent("synchronize", 3))
	w.setPull(3, func(p *ghPullRec) { p.body = "A new description." })
	w.deliverDone(t, "pull_request", guidOf(5), pullEvent("edited", 3))
	var titles []string
	seen := w.changesSeen(t)
	for _, c := range seen {
		titles = append(titles, c.Changes[0].Title)
	}
	if want := []string{"Delivery date on the order page", "Delivery date on the order and the invoice", "Delivery date, reopened", "Delivery date, new commits", "Delivery date, new commits"}; !slices.Equal(titles, want) {
		t.Fatalf("changes seen %q, want %q", titles, want)
	}
	if got := seen[4].Changes[0].Body; got != "A new description." {
		t.Errorf("body %q", got)
	}
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); d.HeadSHA != sha(31) {
		t.Errorf("the record %+v", d)
	}
}

// TestABaseEditSendsThePullRequestWithTheNewBaseRef delivers opened for dana's pull
// request, then edited once a person moved its base from main to release/2: changes seen
// has it again, with release/2 as base_ref.
func TestABaseEditSendsThePullRequestWithTheNewBaseRef(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, personPull())
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"], f.tips["release/2"] = sha(6), sha(8) })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	w.setPull(3, func(p *ghPullRec) { p.base = "release/2" })
	edited := pullEvent("edited", 3)
	edited["changes"] = map[string]any{"base": map[string]any{"ref": map[string]any{"from": "main"}}}
	w.deliverDone(t, "pull_request", guidOf(2), edited)
	var bases []string
	for _, c := range w.changesSeen(t) {
		bases = append(bases, c.Changes[0].BaseRef)
	}
	if want := []string{"main", "release/2"}; !slices.Equal(bases, want) {
		t.Errorf("base_ref %q, want %q", bases, want)
	}
}

// TestABaseThatBreaksTheRuleLeavesOutWritePath delivers opened for dana's pull request
// into a branch of 256 characters: changes seen has it with neither base_ref nor
// write_path. Once a person moves its base to main, edited sends both again.
func TestABaseThatBreaksTheRuleLeavesOutWritePath(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	long := strings.Repeat("b", 256)
	p := personPull()
	p.base = long
	w.gh.mu.Lock()
	w.gh.pulls = append(w.gh.pulls, p)
	w.gh.mu.Unlock()
	w.fake(func(f *watchFake) { f.tips["main"], f.tips[long] = sha(6), sha(8) })
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("opened", 3))
	w.setPull(3, func(p *ghPullRec) { p.base = "main" })
	edited := pullEvent("edited", 3)
	edited["changes"] = map[string]any{"base": map[string]any{"ref": map[string]any{"from": long}}}
	w.deliverDone(t, "pull_request", guidOf(2), edited)
	var got []string
	for _, c := range w.changesSeen(t) {
		got = append(got, c.Changes[0].BaseRef+" "+c.Changes[0].WritePath)
	}
	if want := []string{" ", "main shop-12-delivery-date"}; !slices.Equal(got, want) {
		t.Errorf("base_ref and write_path %q, want %q", got, want)
	}
}

// TestTheSameChangeInOneSecondIsSentOnce sends the body of a change once while its time
// and data stay, again once they change, and again once Qory Apiary did not take it.
func TestTheSameChangeInOneSecondIsSentOnce(t *testing.T) {
	a := &Adapter{}
	req := contracts.ChangesSeen{Version: contracts.Version, Time: "2026-12-08T09:00:00Z", CollectionRef: widgetsRef, Changes: []contracts.SeenChange{{Ref: "#3", URL: "https://github.com/acme/widgets/pull/3", ChangeKind: "pull-request", Title: "Three"}}}
	if a.seenAgain(widgetsRef, req) || !a.seenAgain(widgetsRef, req) {
		t.Fatal("the same body is not kept")
	}
	other := req
	other.Changes = []contracts.SeenChange{{Ref: "#3", URL: "https://github.com/acme/widgets/pull/3", ChangeKind: "pull-request", Title: "Three, edited"}}
	if a.seenAgain(widgetsRef, other) {
		t.Error("a new title is not sent")
	}
	body := other
	body.Changes = []contracts.SeenChange{other.Changes[0]}
	body.Changes[0].Body, body.Changes[0].BodyFormat = "More.", "markdown"
	if a.seenAgain(widgetsRef, body) {
		t.Error("a new body is not sent")
	}
	other = body
	a.seenForget(widgetsRef, other)
	if a.seenAgain(widgetsRef, other) {
		t.Error("a body Qory Apiary did not take is not sent again")
	}
	later := other
	later.Time = "2026-12-08T09:00:01Z"
	if a.seenAgain(widgetsRef, later) || len(a.seenLast) != 1 {
		t.Errorf("a later second: %d kept", len(a.seenLast))
	}
}

// TestAnEntryOnTheBranchOfAPersonsPullRequestLeavesItThePersons watches dana's pull
// request 1 from the entry's branch into main, with a conflict Qory Apiary took, then
// applies an entry for that branch whose previous address points at it: the entry is
// refused, nothing is written to the pull request, and the record keeps it as dana's,
// with the conflict, so its events still name it by change_ref. main's tip, which only
// that pull request goes into, is not watched.
func TestAnEntryOnTheBranchOfAPersonsPullRequestLeavesItThePersons(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pulls = append(f.pulls, &ghPullRec{repo: "acme/widgets", head: testBranch, base: "main", number: 1, sha: sha(6), author: "dana", title: "Dana's", body: "Dana's text."})
	})
	if _, err := watchSeen(w.st, time.Now(), widgetsRef, 42, []github.SeenPull{{Pull: github.PullRead{Number: 1, State: "open", HeadSHA: sha(6), HeadRef: testBranch, BaseRef: "main"}}}); err != nil {
		t.Fatal(err)
	}
	if err := updateWatched(w.st, widgetsRef, time.Now(), func(r *watched) error {
		r.Drafts[1].Open = map[string][]string{contracts.EventChangeConflicted: {sha(6) + "/" + sha(8)}}
		r.Bases["main"] = &watchedBase{Tip: sha(8)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w.apiary.add(changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, update(1))))
	if err := w.feed.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) {
		t.Errorf("reports %v", r)
	}
	if p := w.gh.pullRequests("acme/widgets"); len(p) != 1 || p[0].title != "Dana's" || p[0].body != "Dana's text." {
		t.Errorf("pull requests %+v", p)
	}
	d := watchedDraftOf(t, w.st, widgetsRef, 1)
	if d.byRun() || !d.Person || d.ChangeRequestID != "" || len(d.Open) != 1 {
		t.Errorf("the record %+v", d)
	}
	subject, ok, err := watchSubjectOf(w.st)(widgetsRef, 1)
	if err != nil || !ok || subject.ChangeRef == nil || subject.ChangeRef.Ref != "#1" || subject.ChangeRequestID != "" {
		t.Errorf("the subject %+v, %v, %v", subject, ok, err)
	}
	if watchedSha(w.st, widgetsRef, sha(8)) {
		t.Error("the tip of a base only a person's pull request goes into is watched")
	}
}

// TestTheRoundReadsAgainAPersonsPullRequestWhoseConflictsAreUnknown has the listing
// answer dana's pull request with its merge conflicts not yet worked out, and GitHub
// work them out by the read again at the end of the round: the round reads it alone
// once and sends its conflict.
func TestTheRoundReadsAgainAPersonsPullRequestWhoseConflictsAreUnknown(t *testing.T) {
	w, p, clock := sweeping(t)
	pull := personPull()
	pull.mergeable = nil
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pulls = append(f.pulls, pull)
		f.tips["main"] = sha(6)
		f.answered = func(f *fakeGitHub, request string, body []byte) {
			if request == "POST /graphql" && strings.Contains(string(body), "pullRequests(") {
				f.answered = nil
				pull.mergeable = isFalse
			}
		}
	})
	roundAt(p, clock, 0)
	got := w.eventsSent(t, 2)
	if want := []string{
		"change.conflicted open " + sha(30) + "/" + sha(6) + ": The pull request has merge conflicts with main.",
		"change.handed_over open " + sha(30) + ": The pull request is ready for review.",
	}; !slices.Equal(briefs(got), want) {
		t.Errorf("events %q, want %q", briefs(got), want)
	}
	if n := w.ghRequests("GET /repos/acme/widgets/pulls/3") - w.ghRequests("GET /repos/acme/widgets/pulls/3/"); n != 1 {
		t.Errorf("%d reads of the pull request alone", n)
	}
}

// TestTheRoundComparesAPersonsPullRequestOnlyOnceItMoves runs three rounds over dana's
// pull request: the second, with its head and main's tip as the first read them, reads
// its checks and no compare; the third, after main moved, compares again.
func TestTheRoundComparesAPersonsPullRequestOnlyOnceItMoves(t *testing.T) {
	w, p, clock := sweeping(t)
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pulls = append(f.pulls, personPull())
		f.tips["main"] = sha(6)
	})
	compares := func() int { return w.ghRequests("..." + sha(30)) }
	checks := func() int { return w.ghRequests("/commits/" + sha(30) + "/check-runs") }
	roundAt(p, clock, 0)
	w.eventsSent(t, 2)
	if compares() != 1 || checks() != 1 {
		t.Fatalf("the first round: %d compares, %d check reads", compares(), checks())
	}
	roundAt(p, clock, time.Hour)
	if compares() != 1 || checks() != 2 {
		t.Errorf("the second round: %d compares, %d check reads", compares(), checks())
	}
	setGitHub(w.gh, func(f *fakeGitHub) { f.tips["main"] = sha(7) })
	roundAt(p, clock, 2*time.Hour)
	if compares() != 2 {
		t.Errorf("after main moved: %d compares", compares())
	}
}

// TestTheRoundSendsTheCommentsOfAPersonsPullRequest has the round take dana's pull
// request in changes seen with a comment and an approval made before: neither is sent.
// A comment and an approval made after are sent by the next round, once each, under
// change_ref, and the round after sends nothing more.
func TestTheRoundSendsTheCommentsOfAPersonsPullRequest(t *testing.T) {
	w, p, clock := sweeping(t)
	pull := personPull()
	pull.mergeable, pull.draft = isTrue, true
	approval := func(node string, at time.Time) map[string]any {
		return map[string]any{"node_id": node, "user": map[string]any{"login": "erin"}, "body": "", "state": "APPROVED", "html_url": "https://github.com/acme/widgets/pull/3#pullrequestreview-" + node, "submitted_at": at.Format(time.RFC3339)}
	}
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pulls = append(f.pulls, pull)
		f.tips["main"] = sha(6)
		f.pullComments["issues/3/comments"] = []map[string]any{issueCommentOn(3, "IC_6", pullStart.Add(-2*time.Minute))}
		f.pullComments["pulls/3/reviews"] = []map[string]any{approval("PRR_6", pullStart.Add(-time.Minute))}
	})
	roundAt(p, clock, 0)
	if d := watchedDraftOf(t, w.st, widgetsRef, 3); !d.CommentsFrom.Equal(pullStart) {
		t.Fatalf("the record %+v", d)
	}
	if n := len(w.workItemEvents(t)); n != 0 {
		t.Fatalf("%d events for comments made before", n)
	}
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pullComments["issues/3/comments"] = append(f.pullComments["issues/3/comments"], issueCommentOn(3, "IC_7", pullStart.Add(30*time.Minute)))
		f.pullComments["pulls/3/reviews"] = append(f.pullComments["pulls/3/reviews"], approval("PRR_7", pullStart.Add(31*time.Minute)))
	})
	roundAt(p, clock, time.Hour)
	var got []string
	for _, e := range w.eventsSent(t, 2) {
		if e.Kind != contracts.EventChangeReviewCommented || e.ChangeRef == nil || *e.ChangeRef != (contracts.EventChangeRef{Collection: widgetsRef, Ref: "#3"}) || e.ChangeRequestID != "" {
			t.Fatalf("event %+v", e)
		}
		got = append(got, e.Key+": "+e.Summary)
	}
	if want := []string{"IC_7: dana commented on the pull request.", "PRR_7: erin approved the pull request."}; !slices.Equal(got, want) {
		t.Errorf("comments %q, want %q", got, want)
	}
	roundAt(p, clock, 2*time.Hour)
	w.eventsSent(t, 2)
}
