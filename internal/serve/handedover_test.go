package serve

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
)

// writtenAgain is the entry ch written again with handed_over set to handedOver, as Qory
// Apiary writes it once it has the reply of ch: the same change_request_id, target, title,
// text and data, and a previous with the title of ch and the address of reply.
func writtenAgain(ch contracts.Change, reply contracts.ChangesSubmitted, handedOver bool) contracts.Change {
	again := ch
	again.HandedOver = handedOver
	again.Previous = &contracts.ChangePrevious{Title: ch.Title, Address: reply.Address}
	return again
}

// handOver applies the entry first, then the entry written again with handed_over set to
// handedOver, and returns the reply to the second entry. between runs after the first
// entry, as a person's edit on GitHub does.
func handOver(t *testing.T, w *wired, first contracts.Change, between func(), handedOver bool) contracts.ChangesSubmitted {
	t.Helper()
	w.apiary.add(first)
	w.stepOK(t)
	replies := w.apiary.replies()
	if len(replies) != 1 || replies[0].Address == nil {
		t.Fatalf("the first entry got the replies %+v, reports %v", replies, w.apiary.changeReports())
	}
	if between != nil {
		between()
	}
	again := writtenAgain(first, replies[0], handedOver)
	checkEntries(t, again)
	w.apiary.add(again)
	w.stepOK(t)
	replies = w.apiary.replies()
	if len(replies) != 2 || !cursorIs(w, "c_2") {
		t.Fatalf("the replies are %+v, reports %v", replies, w.apiary.changeReports())
	}
	return replies[1]
}

// replied is the draft of the reply r: its address and action, and the number, title and
// state of its data.
func replied(r contracts.ChangesSubmitted) gotDraft {
	d := replyData(r).Draft
	if d == nil || r.Address == nil {
		return gotDraft{}
	}
	return gotDraft{Number: d.Number, URL: r.Address.URL, Title: d.Title, State: d.State, Action: r.Action}
}

// widgetsPull is pull request 1 of acme/widgets as a reply has it, with state and action.
func widgetsPull(state, action string) gotDraft {
	return gotDraft{Number: 1, URL: "https://github.com/acme/widgets/pull/1", Title: testTitle, State: state, Action: action}
}

// TestAnEntryHandedOverIsMarkedReadyForReview: an entry with handed_over false opens a
// draft, and the same entry written again with true marks it ready for review by GraphQL,
// with no update of the title or the text, with a token that has contents: write, without
// which GitHub refuses the mutation; the reply has the action updated and the state open.
func TestAnEntryHandedOverIsMarkedReadyForReview(t *testing.T) {
	w := newChangeWired(t)
	first := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
	calls := 0
	r := handOver(t, w, first, func() { calls = len(w.gh.pullCalls()) }, true)
	if got, want := replied(r), widgetsPull("open", "updated"); got != want {
		t.Errorf("the reply is %+v, want %+v", got, want)
	}
	if pulls := w.gh.pullRequests("acme/widgets"); len(pulls) != 1 || pulls[0].draft || pulls[0].body != blockOf("Text.") {
		t.Errorf("the pull requests are %+v", pulls)
	}
	if moves := w.gh.pullMoves(); !slices.Equal(moves, []string{"ready 1"}) {
		t.Errorf("the moves are %v", moves)
	}
	if mints := w.pullMints(); len(mints) == 0 || slices.ContainsFunc(mints, func(m string) bool {
		return m != `{"permissions":{"contents":"write","pull_requests":"write"},"repositories":["widgets"]}`
	}) {
		t.Errorf("mints %v", mints)
	}
	if c := pullCallsOf(w, calls); slices.ContainsFunc(c, func(s string) bool { return strings.HasPrefix(s, "PATCH") || strings.HasPrefix(s, "POST") }) {
		t.Errorf("the calls are %v", c)
	}
	if len(w.apiary.changeReports()) != 0 {
		t.Errorf("reports %v", w.apiary.changeReports())
	}
}

// TestAnEntryHandedOverWhoseRequestIsReadyIsKept: a person marked the draft ready for
// review on GitHub, and the entry written again with handed_over true changes nothing:
// no mutation, and the reply has the action kept and the state open.
func TestAnEntryHandedOverWhoseRequestIsReadyIsKept(t *testing.T) {
	w := newChangeWired(t)
	first := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
	r := handOver(t, w, first, func() { editPull(w, "acme/widgets", 1, func(p *ghPullRec) { p.draft = false }) }, true)
	if got, want := replied(r), widgetsPull("open", "kept"); got != want {
		t.Errorf("the reply is %+v, want %+v", got, want)
	}
	if moves := w.gh.pullMoves(); len(moves) != 0 {
		t.Errorf("the moves are %v", moves)
	}
}

// TestAnEntryBackToWorkTurnsTheRequestIntoADraft: an entry with handed_over true opens a
// pull request ready for review, and the same entry written again with false turns it
// into a draft; the reply has the action updated and the state draft.
func TestAnEntryBackToWorkTurnsTheRequestIntoADraft(t *testing.T) {
	w := newChangeWired(t)
	target := targetOf("acme/widgets", 1, openDraft)
	target.ready = true
	r := handOver(t, w, changeOf(testChangeID, testTitle, "Text.", target), nil, false)
	if got, want := replied(r), widgetsPull("draft", "updated"); got != want {
		t.Errorf("the reply is %+v, want %+v", got, want)
	}
	if pulls := w.gh.pullRequests("acme/widgets"); len(pulls) != 1 || !pulls[0].draft {
		t.Errorf("the pull requests are %+v", pulls)
	}
	if moves := w.gh.pullMoves(); !slices.Equal(moves, []string{"draft 1"}) {
		t.Errorf("the moves are %v", moves)
	}
}

// TestAnEntryBackToWorkInARepositoryWithoutDraftsIsKept: acme/widgets cannot have draft
// pull requests, so GraphQL refuses to turn its ready pull request into a draft. The
// entry written again with handed_over false keeps it ready: the reply has the action
// kept and the state open, and no failure report is sent.
func TestAnEntryBackToWorkInARepositoryWithoutDraftsIsKept(t *testing.T) {
	w := newChangeWired(t)
	setGitHub(w.gh, func(f *fakeGitHub) { f.noDrafts = map[string]bool{"acme/widgets": true} })
	target := targetOf("acme/widgets", 1, openDraft)
	target.ready = true
	r := handOver(t, w, changeOf(testChangeID, testTitle, "Text.", target), nil, false)
	if got, want := replied(r), widgetsPull("open", "kept"); got != want {
		t.Errorf("the reply is %+v, want %+v", got, want)
	}
	if pulls := w.gh.pullRequests("acme/widgets"); len(pulls) != 1 || pulls[0].draft {
		t.Errorf("the pull requests are %+v", pulls)
	}
	if moves := w.gh.pullMoves(); !slices.Equal(moves, []string{"draft 1"}) || len(w.apiary.changeReports()) != 0 {
		t.Errorf("the moves are %v, reports %v", moves, w.apiary.changeReports())
	}
}

// TestALaterVersionHandedOverUpdatesTheTextAndTheState: a later version with a new title
// and text and handed_over true updates the draft's title and text and marks it ready for
// review; the reply has the new title, the action updated and the state open.
func TestALaterVersionHandedOverUpdatesTheTextAndTheState(t *testing.T) {
	w := newChangeWired(t)
	w.apiary.add(changeOf(testChangeID, testTitle, "First text.", targetOf("acme/widgets", 1, openDraft)))
	w.stepOK(t)
	target := targetOf("acme/widgets", 2, update(1))
	target.ready = true
	second := previously(changeOf(testChangeID2, "Fix the widget well", "Second text.", target), testTitle)
	checkEntries(t, second)
	w.apiary.add(second)
	w.stepOK(t)
	pulls := w.gh.pullRequests("acme/widgets")
	if len(pulls) != 1 || pulls[0].draft || pulls[0].title != "Fix the widget well" || pulls[0].body != blockOf("Second text.") {
		t.Fatalf("the pull requests are %+v", pulls)
	}
	want := gotDraft{Number: 1, URL: "https://github.com/acme/widgets/pull/1", Title: "Fix the widget well", State: "open", Action: "updated"}
	if replies := w.apiary.replies(); len(replies) != 2 || replied(replies[1]) != want {
		t.Errorf("the replies are %+v, want %+v", replies, want)
	}
	if moves := w.gh.pullMoves(); !slices.Equal(moves, []string{"ready 1"}) {
		t.Errorf("the moves are %v", moves)
	}
}

// TestAFailedMoveIsReportedOrTriedAgain: GraphQL answers the mutation with an error. A
// FORBIDDEN error is reported as not_permitted and an UNPROCESSABLE one as refused, each
// with a detail that starts with the fix and has GraphQL's type and message, and no reply.
// RATE_LIMITED on each of its 5 tries, an error with no type, and a type that the adapter
// does not know fail the step, with no report; once GraphQL answers again, the next step
// marks the draft ready and replies updated.
func TestAFailedMoveIsReportedOrTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason, fix string
	}{
		{"forbidden", `{"data":{"moved":null},"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`, github.ReasonNotPermitted, github.FixPermission},
		{"unprocessable", `{"data":{"moved":null},"errors":[{"type":"UNPROCESSABLE","message":"Pull request is in clean status"}]}`, github.ReasonRefused, github.FixForgeRefused},
		{"rate limited", `{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`, "", ""},
		{"untyped", `{"data":null,"errors":[{"message":"Something went wrong while executing your query."}]}`, "", ""},
		{"another type", `{"data":null,"errors":[{"type":"SERVICE_UNAVAILABLE","message":"Try again later."}]}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newChangeWired(t)
			w.adapter.pacers = map[int64]*github.Pacer{42: {Sleep: func(context.Context, time.Duration) error { return nil }}}
			first := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
			w.apiary.add(first)
			w.stepOK(t)
			setGitHub(w.gh, func(f *fakeGitHub) { f.moveFail = tc.body })
			w.apiary.add(writtenAgain(first, w.apiary.replies()[0], true))
			err := w.feed.step(context.Background())
			if tc.reason == "" {
				if err == nil || len(w.apiary.changeReports()) != 0 || len(w.apiary.replies()) != 1 || cursorIs(w, "c_2") {
					t.Fatalf("the step returned %v, reports %v, replies %d", err, w.apiary.changeReports(), len(w.apiary.replies()))
				}
				setGitHub(w.gh, func(f *fakeGitHub) { f.moveFail = "" })
				w.stepOK(t)
				replies := w.apiary.replies()
				if len(replies) != 2 || replied(replies[1]) != widgetsPull("open", "updated") || len(w.apiary.changeReports()) != 0 || !cursorIs(w, "c_2") {
					t.Errorf("the replies are %+v, reports %v", replies, w.apiary.changeReports())
				}
				return
			}
			if err != nil {
				t.Fatalf("step: %v", err)
			}
			if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets " + tc.reason}) || len(w.apiary.replies()) != 1 {
				t.Errorf("reports %v, replies %d", r, len(w.apiary.replies()))
			}
			var e struct {
				Errors []struct{ Type, Message string }
			}
			json.Unmarshal([]byte(tc.body), &e)
			if d := detailOf(w, 0); !strings.HasPrefix(d, tc.fix+" ") || !strings.Contains(d, e.Errors[0].Type+": "+e.Errors[0].Message) || strings.Contains(d, "returned 200") {
				t.Errorf("the detail is %q", d)
			}
			if pulls := w.gh.pullRequests("acme/widgets"); len(pulls) != 1 || !pulls[0].draft {
				t.Errorf("the pull requests are %+v", pulls)
			}
		})
	}
}

// TestAMoveThatFailsAfterTheUpdateIsTriedAgainAlone: a later version with a new title and
// text and handed_over true updates the draft, and the move fails with an error that may
// pass. The next step finds the title and the text as the entry has them, sends no second
// PATCH, marks the draft ready, and replies updated.
func TestAMoveThatFailsAfterTheUpdateIsTriedAgainAlone(t *testing.T) {
	w := newChangeWired(t)
	w.apiary.add(changeOf(testChangeID, testTitle, "First text.", targetOf("acme/widgets", 1, openDraft)))
	w.stepOK(t)
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.moveFail = `{"data":null,"errors":[{"message":"Something went wrong while executing your query."}]}`
	})
	target := targetOf("acme/widgets", 2, update(1))
	target.ready = true
	w.apiary.add(previously(changeOf(testChangeID2, "Fix the widget well", "Second text.", target), testTitle))
	if err := w.feed.step(context.Background()); err == nil {
		t.Fatal("the step with a failed move returned no error")
	}
	setGitHub(w.gh, func(f *fakeGitHub) { f.moveFail = "" })
	w.stepOK(t)
	patches := 0
	for _, c := range pullCallsOf(w, 0) {
		if strings.HasPrefix(c, "PATCH") {
			patches++
		}
	}
	pulls := w.gh.pullRequests("acme/widgets")
	if patches != 1 || len(pulls) != 1 || pulls[0].draft || pulls[0].title != "Fix the widget well" || pulls[0].body != blockOf("Second text.") {
		t.Fatalf("%d updates, the pull requests are %+v", patches, pulls)
	}
	want := gotDraft{Number: 1, URL: "https://github.com/acme/widgets/pull/1", Title: "Fix the widget well", State: "open", Action: "updated"}
	if replies := w.apiary.replies(); len(replies) != 2 || replied(replies[1]) != want || len(w.apiary.changeReports()) != 0 {
		t.Errorf("the replies are %+v, want %+v; reports %v", replies, want, w.apiary.changeReports())
	}
	if moves := w.gh.pullMoves(); !slices.Equal(moves, []string{"ready 1", "ready 1"}) {
		t.Errorf("the moves are %v", moves)
	}
}

// TestAnEntryWithoutABooleanHandedOverIsRefused: an entry without handed_over, or with
// null, a string or a number, is reported as refused with a detail that starts with the
// fix, and nothing is sent to GitHub. The page is read, and the entry after it is applied.
func TestAnEntryWithoutABooleanHandedOverIsRefused(t *testing.T) {
	for name, value := range map[string]any{"absent": absentMember{}, "null": nil, "a string": "true", "a number": 1} {
		t.Run(name, func(t *testing.T) {
			w := newChangeWired(t)
			w.apiary.add(changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft)))
			w.apiary.withMembers(0, map[string]any{"handed_over": value})
			w.stepOK(t)
			w.gh.mu.Lock()
			sent := slices.Clone(w.gh.requests)
			w.gh.mu.Unlock()
			if len(sent) != 0 {
				t.Errorf("GitHub was sent %v", sent)
			}
			w.apiary.add(changeOf(testChangeID, testTitle, "Text.", targetOf("acme/gadgets", 1, openDraft)))
			w.stepOK(t)
			if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) {
				t.Errorf("reports %v", r)
			}
			if d, want := detailOf(w, 0), fixHandedOver+" The entry's handed_over is missing or is not true or false."; d != want {
				t.Errorf("the detail is %q, want %q", d, want)
			}
			if len(w.gh.pullRequests("acme/widgets")) != 0 || len(w.gh.pullRequests("acme/gadgets")) != 1 || !cursorIs(w, "c_2") {
				t.Errorf("acme/widgets has %d pull requests, acme/gadgets %d", len(w.gh.pullRequests("acme/widgets")), len(w.gh.pullRequests("acme/gadgets")))
			}
		})
	}
}

// TestDataDraftIsIgnored: the data's draft, which the schema of the kind no longer
// defines, does not change what handed_over asks for: data with draft true and
// handed_over true opens a ready pull request, and data with draft false and handed_over
// false opens a draft.
func TestDataDraftIsIgnored(t *testing.T) {
	for _, handedOver := range []bool{true, false} {
		w := newChangeWired(t)
		target := targetOf("acme/widgets", 1, openDraft)
		target.ready = handedOver
		entry := changeOf(testChangeID, testTitle, "Text.", target)
		var data map[string]any
		json.Unmarshal(entry.Data, &data)
		data["draft"] = handedOver
		entry.Data, _ = json.Marshal(data)
		w.apiary.add(entry)
		w.stepOK(t)
		if pulls := w.gh.pullRequests("acme/widgets"); len(pulls) != 1 || pulls[0].draft == handedOver {
			t.Errorf("handed_over %v: the pull requests are %+v", handedOver, pulls)
		}
	}
}

// TestAPersonsPullRequestIsNeverMovedByHandedOver: dana's pull request from the entry's
// branch into its base is in the state that the entry's handed_over does not ask for, a
// draft for true and ready for false, with a previous address that points at it and
// with none. No mutation is sent and nothing is written to it: the entry is refused with
// the fix alone, as for any pull request of a person on the branch.
func TestAPersonsPullRequestIsNeverMovedByHandedOver(t *testing.T) {
	for _, handedOver := range []bool{true, false} {
		for _, draft := range []*draftAsk{update(1), openDraft} {
			w := newChangeWired(t)
			setGitHub(w.gh, func(f *fakeGitHub) {
				f.pulls = append(f.pulls, &ghPullRec{repo: "acme/widgets", head: testBranch, base: "main", number: 1, author: "dana", title: "Dana's", body: "Dana's text.", draft: handedOver})
			})
			target := targetOf("acme/widgets", 1, draft)
			target.ready = handedOver
			w.apiary.add(changeOf(testChangeID, testTitle, "Text.", target))
			if err := w.feed.step(context.Background()); err != nil {
				t.Fatal(err)
			}
			if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || len(w.apiary.replies()) != 0 {
				t.Errorf("handed_over %v, number %d: reports %v, replies %d", handedOver, draft.Number, r, len(w.apiary.replies()))
			}
			if d := detailOf(w, 0); d != "Another pull request is open on branch "+testBranch+". Close it, then run the stage again." {
				t.Errorf("handed_over %v, number %d: the detail is %q", handedOver, draft.Number, d)
			}
			if moves := w.gh.pullMoves(); len(moves) != 0 {
				t.Errorf("handed_over %v, number %d: the moves are %v", handedOver, draft.Number, moves)
			}
			pulls := w.gh.pullRequests("acme/widgets")
			if len(pulls) != 1 || pulls[0].draft != handedOver || pulls[0].title != "Dana's" || pulls[0].body != "Dana's text." {
				t.Errorf("handed_over %v, number %d: pull requests %+v", handedOver, draft.Number, pulls)
			}
			if c := w.gh.pullCalls(); slices.ContainsFunc(c, func(s string) bool { return strings.HasPrefix(s, "PATCH") }) {
				t.Errorf("handed_over %v, number %d: the calls are %v", handedOver, draft.Number, c)
			}
		}
	}
}
