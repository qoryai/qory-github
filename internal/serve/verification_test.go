package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// verificationMark is the first line of the comment with the verification.
const verificationMark = "<!-- qory:verification -->"

// newerLine is the line of the comment that says that newer commits were not verified.
const newerLine = "Newer changes have not been verified.\n"

// pullCommentAPI answers the requests that write a comment on a pull request of
// acme/widgets, POST issues/{number}/comments and PATCH issues/comments/{id}, unless
// pullFail answers them, and reports whether r is one. The comment is then in both lists
// of the pull request's comments, f.comments and f.pullComments. A comment on a number that
// f.pulls does not have is left to [fakeGitHub.ServeHTTP]. f.mu is held.
func (f *fakeGitHub) pullCommentAPI(w http.ResponseWriter, r *http.Request, b []byte) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/repositories/"+widgetsRef+"/issues/")
	id, edit := strings.CutPrefix(rest, "comments/")
	number, post := strings.CutSuffix(rest, "/comments")
	n, _ := strconv.Atoi(number)
	edit = edit && r.Method == http.MethodPatch
	post = post && r.Method == http.MethodPost && slices.ContainsFunc(f.pulls, func(p *ghPullRec) bool { return p.repo == "acme/widgets" && p.number == n })
	if !ok || !edit && !post {
		return false
	}
	if f.pullFail != nil {
		if status, body := f.pullFail(r.Method, r.URL.Path); status != 0 {
			w.WriteHeader(status)
			io.WriteString(w, body)
			return true
		}
	}
	var req struct {
		Body string `json:"body"`
	}
	json.Unmarshal(b, &req)
	if edit {
		for _, comments := range f.comments {
			for _, c := range comments {
				if n, _ := c["id"].(int); strconv.Itoa(n) == id {
					c["body"] = req.Body
					json.NewEncoder(w).Encode(c)
					return true
				}
			}
		}
		w.WriteHeader(404)
		return true
	}
	f.addPullComment(n, "IC_own", testSlug+"[bot]", "Bot", req.Body)
	w.WriteHeader(201)
	io.WriteString(w, `{"id":1}`)
	return true
}

// addPullComment adds a comment to the pull request n of acme/widgets, made a minute
// before pullStart. f.mu is held.
func (f *fakeGitHub) addPullComment(n int, node, login, kind, body string) {
	c := map[string]any{
		"id": 100*n + len(f.comments[n]), "node_id": node, "body": body, "user": map[string]any{"login": login, "type": kind},
		"html_url":   "https://github.com/acme/widgets/pull/" + strconv.Itoa(n) + "#issuecomment-1",
		"created_at": pullStart.Add(-time.Minute).Format(time.RFC3339),
	}
	f.comments[n] = append(f.comments[n], c)
	if f.pullComments != nil {
		path := "issues/" + strconv.Itoa(n) + "/comments"
		f.pullComments[path] = append(f.pullComments[path], c)
	}
}

// commentsOn are the texts of the comments on the pull request 1 of acme/widgets.
func (w *wired) commentsOn() []string {
	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()
	var out []string
	for _, c := range w.gh.comments[1] {
		out = append(out, c["body"].(string))
	}
	return out
}

// commentWrites is how many comments were posted or edited on GitHub, failed ones too.
func (w *wired) commentWrites() int {
	return w.ghRequests("POST /repositories/"+widgetsRef+"/issues/") + w.ghRequests("PATCH /repositories/"+widgetsRef+"/issues/comments/")
}

// verified is a verification of the commit version with two criteria, the second one met
// or not.
func verified(version string, second string) *contracts.ChangeVerification {
	proof := func(kind string) []contracts.CriterionProof {
		return []contracts.CriterionProof{{URL: "https://qory.example/proof/" + kind, Kind: kind}}
	}
	return &contracts.ChangeVerification{Version: version, URL: "https://qory.example/work/42", Criteria: []contracts.VerifiedCriterion{
		{Text: "The list has ten widgets", State: contracts.CriterionMet, Proof: proof(contracts.ProofRecord)},
		{Text: "The footer opens the right page", State: second, Proof: proof(contracts.ProofFilm)},
	}}
}

// verifiedComment is the comment for [verified].
func verifiedComment(version string, second string, newer bool) string {
	count, sign, line := "1", "✗", ""
	if second == contracts.CriterionMet {
		count, sign = "2", "✓"
	}
	if newer {
		line = newerLine
	}
	return verificationMark + "\n**Verified: " + count + " of 2 criteria met**\n" + line +
		"\n✓ The list has ten widgets · [proof](<https://qory.example/proof/record>)" +
		"\n" + sign + " The footer opens the right page · [film](<https://qory.example/proof/film>)" +
		"\n\nChecked on commit " + version[:7] + " · [Open in Qory](<https://qory.example/work/42>)"
}

// applyVerified applies the entry ch and returns its reply's action.
func applyVerified(t *testing.T, w *wired, ch contracts.Change) string {
	t.Helper()
	checkEntries(t, ch)
	w.apiary.add(ch)
	w.stepOK(t)
	replies := w.apiary.replies()
	if len(replies) == 0 || len(w.apiary.changeReports()) != 0 {
		t.Fatalf("replies %+v, reports %v", replies, w.apiary.changeReports())
	}
	return replies[len(replies)-1].Action
}

// verifiedEntry is the entry of the pull request 1 of acme/widgets, written again with v.
func verifiedEntry(v *contracts.ChangeVerification) contracts.Change {
	ch := previously(changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, update(1))), testTitle)
	ch.Verification = v
	return ch
}

// TestTheVerificationIsKeptInOneComment applies the entries of one pull request, whose
// head is sha(2): the first has no verification and posts no comment. The next posts one.
// The same verification again changes nothing, another one edits the comment, and an entry
// without one leaves it. The token has the permissions it had before.
func TestTheVerificationIsKeptInOneComment(t *testing.T) {
	w := newChangeWired(t)
	setGitHub(w.gh, func(f *fakeGitHub) { f.pullHead = sha(2) })
	if got := applyVerified(t, w, changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))); got != "created" || len(w.commentsOn()) != 0 {
		t.Fatalf("the action is %s, the comments %q", got, w.commentsOn())
	}
	for _, step := range []struct {
		name         string
		v            *contracts.ChangeVerification
		action, want string
		writes       int
	}{
		{"first", verified(sha(2), contracts.CriterionNotMet), "updated", verifiedComment(sha(2), contracts.CriterionNotMet, false), 1},
		{"again", verified(sha(2), contracts.CriterionNotMet), "kept", verifiedComment(sha(2), contracts.CriterionNotMet, false), 1},
		{"changed", verified(sha(2), contracts.CriterionMet), "updated", verifiedComment(sha(2), contracts.CriterionMet, false), 2},
		{"without", nil, "kept", verifiedComment(sha(2), contracts.CriterionMet, false), 2},
		{"an older commit", verified(sha(1), contracts.CriterionMet), "updated", verifiedComment(sha(1), contracts.CriterionMet, true), 3},
	} {
		action := applyVerified(t, w, verifiedEntry(step.v))
		if got := w.commentsOn(); action != step.action || !slices.Equal(got, []string{step.want}) || w.commentWrites() != step.writes {
			t.Errorf("%s: the action is %s, %d writes, the comments %q", step.name, action, w.commentWrites(), got)
		}
	}
	if mints := w.pullMints(); slices.ContainsFunc(mints, func(m string) bool {
		return m != `{"permissions":{"contents":"write","pull_requests":"write"},"repositories":["widgets"]}`
	}) {
		t.Errorf("mints %v", mints)
	}
}

// TestAMarkThatSomebodyElsePastedIsNotTheComment has dana and another bot paste the
// comment on the pull request: the adapter posts its comment and leaves theirs.
func TestAMarkThatSomebodyElsePastedIsNotTheComment(t *testing.T) {
	w := newChangeWired(t)
	pasted := verificationMark + "\nAll good."
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pulls = append(f.pulls, &ghPullRec{repo: "acme/widgets", head: testBranch, base: "main", number: 1, title: testTitle, body: blockOf("Text."), draft: true, sha: sha(2)})
		f.addPullComment(1, "IC_1", "dana", "User", pasted)
		f.addPullComment(1, "IC_2", "other[bot]", "Bot", pasted)
	})
	action := applyVerified(t, w, verifiedEntry(verified(sha(2), contracts.CriterionMet)))
	if got := w.commentsOn(); action != "updated" || !slices.Equal(got, []string{pasted, pasted, verifiedComment(sha(2), contracts.CriterionMet, false)}) {
		t.Errorf("the action is %s, the comments %q", action, got)
	}
}

// TestAFailedCommentIsTriedAgainAlone has the entry mark the draft ready and post the
// comment, whose request fails with a 502, before GitHub makes the comment or after. The
// step fails with no report. The next step does not mark the pull request again, and one
// comment is there.
func TestAFailedCommentIsTriedAgainAlone(t *testing.T) {
	for name, made := range map[string]bool{"not made": false, "made": true} {
		t.Run(name, func(t *testing.T) {
			w := newChangeWired(t)
			setGitHub(w.gh, func(f *fakeGitHub) { f.pullHead = sha(2) })
			applyVerified(t, w, changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft)))
			want := verifiedComment(sha(2), contracts.CriterionMet, false)
			setGitHub(w.gh, func(f *fakeGitHub) {
				f.pullFail = func(method, path string) (int, string) {
					if method != "POST" || !strings.HasSuffix(path, "/issues/1/comments") {
						return 0, ""
					}
					if made && len(f.comments[1]) == 0 {
						f.addPullComment(1, "IC_own", testSlug+"[bot]", "Bot", want)
					}
					return 502, `{"message":"Bad Gateway"}`
				}
			})
			again := verifiedEntry(verified(sha(2), contracts.CriterionMet))
			again.HandedOver = true
			w.apiary.add(again)
			if err := w.feed.step(context.Background()); err == nil || len(w.apiary.changeReports()) != 0 || len(w.apiary.replies()) != 1 {
				t.Fatalf("the step returned %v, reports %v, %d replies", err, w.apiary.changeReports(), len(w.apiary.replies()))
			}
			setGitHub(w.gh, func(f *fakeGitHub) { f.pullFail = nil })
			w.stepOK(t)
			if got := w.commentsOn(); !slices.Equal(got, []string{want}) || len(w.apiary.replies()) != 2 {
				t.Errorf("the comments are %q, %d replies", got, len(w.apiary.replies()))
			}
			if moves := w.gh.pullMoves(); !slices.Equal(moves, []string{"ready 1"}) {
				t.Errorf("the moves are %v", moves)
			}
		})
	}
}

// TestARefusedCommentIsReported has GitHub return 403 to the comment: the entry is
// reported as not_permitted, with the fix first.
func TestARefusedCommentIsReported(t *testing.T) {
	w := newChangeWired(t)
	setGitHub(w.gh, failAt("POST", "/repositories/"+widgetsRef+"/issues/1/comments", 403, `{"message":"Resource not accessible by integration"}`))
	ch := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
	ch.Verification = verified(sha(2), contracts.CriterionMet)
	w.apiary.add(ch)
	w.stepOK(t)
	if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets not_permitted"}) || len(w.apiary.replies()) != 0 {
		t.Fatalf("reports %v, %d replies", r, len(w.apiary.replies()))
	}
	if d := detailOf(w, 0); d != github.FixPermission+" GitHub returned 403: Resource not accessible by integration" {
		t.Errorf("the detail is %q", d)
	}
}

// TestAVerificationThatBreaksTheContractIsRefusedBeforeAnyRequest: a version that is no
// commit, an address with a character that could end the link, and an unknown state or
// kind are reported as refused, and nothing is sent to GitHub.
func TestAVerificationThatBreaksTheContractIsRefusedBeforeAnyRequest(t *testing.T) {
	for name, change := range map[string]func(v *contracts.ChangeVerification){
		"version": func(v *contracts.ChangeVerification) { v.Version = "main" },
		"url":     func(v *contracts.ChangeVerification) { v.URL = "http://qory.example/work/42" },
		"proof":   func(v *contracts.ChangeVerification) { v.Criteria[0].Proof[0].URL = "https://qory.example/>)" },
		"state":   func(v *contracts.ChangeVerification) { v.Criteria[0].State = "maybe" },
		"kind":    func(v *contracts.ChangeVerification) { v.Criteria[0].Proof[0].Kind = "file" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newChangeWired(t)
			ch := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
			ch.Verification = verified(sha(2), contracts.CriterionMet)
			change(ch.Verification)
			w.apiary.add(ch)
			w.stepOK(t)
			if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || w.ghRequests("/") != 0 {
				t.Errorf("reports %v, %d requests to GitHub", r, w.ghRequests("/"))
			}
		})
	}
}

// TestAHeadThatMovesWhileTheCommentIsPostedIsInIt has a webhook's read save the head
// sha(9) while the entry posts the comment for sha(2), and nothing reads the pull request
// again: the comment has the line about newer commits.
func TestAHeadThatMovesWhileTheCommentIsPostedIsInIt(t *testing.T) {
	w := newWatchWired(t)
	w.adapter.stopRechecks()
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pullHead = sha(2)
		f.tips["main"] = sha(6)
		f.answered = func(f *fakeGitHub, request string, _ []byte) {
			if !strings.HasPrefix(request, "POST ") || !strings.Contains(request, "/issues/1/comments") {
				return
			}
			f.pulls[0].sha = sha(9)
			if err := w.adapter.events.applyWatch(widgetsRef, watchReads{Pulls: map[int]pullReads{1: {Pull: pullAt(sha(9), isTrue)}}, At: w.adapter.clock()}); err != nil {
				t.Error(err)
			}
		}
	})
	ch := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 1, openDraft))
	ch.Verification = verified(sha(2), contracts.CriterionMet)
	applyVerified(t, w, ch)
	if got := w.commentsOn(); !slices.Equal(got, []string{verifiedComment(sha(2), contracts.CriterionMet, true)}) {
		t.Errorf("the comments are %q", got)
	}
}

// roundTrip is an [http.RoundTripper] as a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestAWebhookDoesNotWriteAnOldOutcomeOverANewOne has a webhook load the verification of
// sha(5) for the head sha(7), and holds the mint of its token, which comes before its
// requests for the comment, while the feed applies the verification of sha(7). The webhook
// goes on once the feed is done, or, as the feed waits for the pull request's turn, after
// 300 ms. The comment has the verification of sha(7).
func TestAWebhookDoesNotWriteAnOldOutcomeOverANewOne(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.adapter.stopRechecks()
	held, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	w.adapter.GitHub.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			if strings.Contains(string(b), `"pull_requests":"write"`) && armed.CompareAndSwap(true, false) {
				close(held)
				<-release
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.setPull(1, func(p *ghPullRec) { p.head, p.title, p.body = testBranch, testTitle, blockOf("Text.") })
	applyVerified(t, w, verifiedEntry(verified(sha(5), contracts.CriterionNotMet)))

	w.setPull(1, func(p *ghPullRec) { p.sha = sha(7) })
	w.adapter.forgetTokens(42)
	armed.Store(true)
	b, _ := json.Marshal(pullEvent("synchronize", 1))
	if rec := post(w.mux, "pull_request", guidOf(1), string(b), sign(string(b))); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d", rec.Code)
	}
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the webhook minted no token for the comment")
	}
	w.apiary.add(verifiedEntry(verified(sha(7), contracts.CriterionMet)))
	fed := make(chan error, 1)
	go func() { fed <- w.feed.step(context.Background()) }()
	var err error
	select {
	case err = <-fed:
		close(release)
	case <-time.After(300 * time.Millisecond):
		close(release)
		err = <-fed
	}
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the webhook handled", func() bool { return state(w.st, guidOf(1)) == store.Done })
	if got := w.commentsOn(); !slices.Equal(got, []string{verifiedComment(sha(7), contracts.CriterionMet, false)}) {
		t.Errorf("the comments are %q", got)
	}
}

// TestAWebhookAboutNewCommitsUpdatesTheComment delivers synchronize for a pull request
// verified at sha(5): at sha(7) the line about newer commits is added, a second delivery
// writes nothing, and back at sha(5) the line is gone. A failed edit is made by the next
// delivery. On a pull request with no comment, nothing is posted.
func TestAWebhookAboutNewCommitsUpdatesTheComment(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	w.watchPull(t, 2, sha(5), "main", isTrue)
	w.fake(func(f *watchFake) { f.tips["main"] = sha(6) })
	w.setPull(1, func(p *ghPullRec) { p.head, p.title, p.body = testBranch, testTitle, blockOf("Text.") })
	applyVerified(t, w, verifiedEntry(verified(sha(5), contracts.CriterionMet)))
	w.adapter.stopRechecks()
	for i, step := range []struct {
		pull   int
		head   string
		newer  bool
		writes int
	}{{1, sha(7), true, 2}, {1, sha(8), true, 2}, {1, sha(5), false, 3}, {2, sha(7), false, 3}} {
		w.setPull(step.pull, func(p *ghPullRec) { p.sha = step.head })
		w.deliverDone(t, "pull_request", guidOf(i+1), pullEvent("synchronize", step.pull))
		if got := w.commentsOn(); !slices.Equal(got, []string{verifiedComment(sha(5), contracts.CriterionMet, step.newer)}) || w.commentWrites() != step.writes {
			t.Errorf("step %d: %d writes, the comments %q", i, w.commentWrites(), got)
		}
	}
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.pullFail = func(method, _ string) (int, string) {
			if method == "PATCH" {
				return 403, `{"message":"Resource not accessible by integration"}`
			}
			return 0, ""
		}
	})
	w.setPull(1, func(p *ghPullRec) { p.sha = sha(7) })
	w.deliver(t, "pull_request", guidOf(10), pullEvent("synchronize", 1))
	setGitHub(w.gh, func(f *fakeGitHub) { f.pullFail = nil })
	w.deliverDone(t, "pull_request", guidOf(11), pullEvent("synchronize", 1))
	if got := w.commentsOn(); !slices.Equal(got, []string{verifiedComment(sha(5), contracts.CriterionMet, true)}) {
		t.Errorf("after a failed edit the comments are %q", got)
	}
}

// TestTheRoundUpdatesTheCommentAndDoesNotSendIt has the round find new commits on a pull
// request verified at sha(5), with no webhook: it adds the line to the comment. It sends
// the comments of dana, who pasted the mark, and of the App's bot, and not the comment
// with the verification.
func TestTheRoundUpdatesTheCommentAndDoesNotSendIt(t *testing.T) {
	w, p, clock := sweeping(t)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	setGitHub(w.gh, func(f *fakeGitHub) {
		f.tips["main"] = sha(6)
		f.addPullComment(1, "IC_dana", "dana", "User", verificationMark)
		f.addPullComment(1, "IC_bot", testSlug+"[bot]", "Bot", "Another comment.")
	})
	repo := watchRepo{installation: 42, id: widgetsID, ref: widgetsRef, repo: github.Repository{Owner: "acme", Name: "widgets"}}
	if changed, err := w.adapter.keepVerification(context.Background(), repo, 1, verified(sha(5), contracts.CriterionMet)); err != nil || !changed {
		t.Fatalf("changed %v, %v", changed, err)
	}
	w.setPull(1, func(p *ghPullRec) { p.sha = sha(7) })
	roundAt(p, clock, 0)
	if got := w.commentsOn(); len(got) != 3 || got[2] != verifiedComment(sha(5), contracts.CriterionMet, true) {
		t.Errorf("the comments are %q", got)
	}
	var keys []string
	for _, e := range w.eventsSent(t, 2) {
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"IC_bot", "IC_dana"}) {
		t.Errorf("events %v", keys)
	}
}

// TestAWebhookAboutTheCommentSendsNothing delivers issue_comment created for the comment
// with the verification, for another comment of the App's bot, and for dana's comment with
// the mark pasted: the last two are sent.
func TestAWebhookAboutTheCommentSendsNothing(t *testing.T) {
	w := newWatchWired(t)
	linkCollection(w.st, widgetsRef)
	w.watchPull(t, 1, sha(5), "main", isTrue)
	for i, c := range []struct{ node, login, kind, body string }{
		{"IC_own", testSlug + "[bot]", "Bot", verifiedComment(sha(5), contracts.CriterionMet, false)},
		{"IC_bot", testSlug + "[bot]", "Bot", "Another comment."},
		{"IC_dana", "dana", "User", verificationMark},
	} {
		w.deliverDone(t, "issue_comment", guidOf(i+1), map[string]any{
			"action": "created", "installation": map[string]any{"id": 42}, "repository": widgetsRepo(),
			"issue":   map[string]any{"number": 1, "pull_request": map[string]any{"url": "https://api.github.com/repos/acme/widgets/pulls/1"}},
			"comment": map[string]any{"node_id": c.node, "user": map[string]any{"login": c.login, "type": c.kind}, "body": c.body, "html_url": "https://github.com/acme/widgets/pull/1#issuecomment-1", "created_at": "2026-12-01T09:00:00Z"},
		})
	}
	var keys []string
	for _, e := range w.eventsSent(t, 2) {
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"IC_bot", "IC_dana"}) {
		t.Errorf("events %v", keys)
	}
}
