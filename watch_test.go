package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
)

// The commits the watch tests use: a pull request's head and its base branch's tip.
var (
	headSHA = strings.Repeat("a", 40)
	baseSHA = strings.Repeat("b", 40)
)

// watchReply is one answer of [fakeWatchAPI]: a status, zero for 200, a body, the path
// and query of the next page, which the Link header links to, and the address of a
// redirect.
type watchReply struct {
	status   int
	body     string
	next     string
	location string
}

// fakeWatchAPI is GitHub's API for the reads of [Watch]: it answers each request by its
// escaped path and query, as replies has it, and 404 otherwise. It records the requests
// and their Authorization.
type fakeWatchAPI struct {
	replies map[string]watchReply
	mu      sync.Mutex
	asked   []string
	auth    []string
	url     string
}

func (f *fakeWatchAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	target := r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	f.asked = append(f.asked, target)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	a, ok := f.replies[target]
	if !ok || r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
		return
	}
	if a.next != "" {
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, f.url, a.next))
	}
	if a.location != "" {
		w.Header().Set("Location", a.location)
	}
	if a.status != 0 {
		w.WriteHeader(a.status)
	}
	io.WriteString(w, a.body)
}

// watchOn serves replies and returns a [Watch] of octo/app on it, with a token that
// reads commit statuses.
func watchOn(t *testing.T, replies map[string]watchReply) (Watch, *fakeWatchAPI) {
	t.Helper()
	f := &fakeWatchAPI{replies: replies}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	tok := WatchToken{InstallationToken: InstallationToken{Token: fakeToken}, Statuses: true}
	return Watch{Client: Client{API: srv.URL}, Token: tok, Repository: Repository{Owner: "octo", Name: "app"}}, f
}

// pullJSON is a pull request as GitHub answers it, with mergeable as given, null, true or
// false.
func pullJSON(state string, merged, draft bool, mergeable string) string {
	return fmt.Sprintf(`{"number":7,"state":%q,"merged":%t,"draft":%t,"mergeable":%s,"mergeable_state":"behind","merge_commit_sha":%q,"head":{"ref":"qory/wi_1","sha":%q},"base":{"ref":"main","sha":%q}}`, state, merged, draft, mergeable, mergeSHA, headSHA, baseSHA)
}

// mergeSHA is the merge_commit_sha of [pullJSON].
var mergeSHA = strings.Repeat("c", 40)

// TestPullReadsMergeableTheHeadAndTheBase: the pull request's state, merged, draft,
// mergeable (true, false or null), head commit, head branch and base branch are read,
// with the token, from GET /repos/{owner}/{repo}/pulls/{number}. merge_commit_sha is
// read for a merged pull request alone: an open one has a test merge commit there.
func TestPullReadsMergeableTheHeadAndTheBase(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name, body string
		want       PullRead
	}{
		{"open and mergeable", pullJSON("open", false, false, "true"), PullRead{State: "open", Mergeable: &yes}},
		{"a conflicting draft", pullJSON("open", false, true, "false"), PullRead{State: "open", Draft: true, Mergeable: &no}},
		{"mergeable not computed yet", pullJSON("open", false, false, "null"), PullRead{State: "open"}},
		{"merged", pullJSON("closed", true, false, "null"), PullRead{State: "closed", Merged: true, MergeCommitSHA: mergeSHA}},
		{"closed", pullJSON("closed", false, false, "null"), PullRead{State: "closed"}},
	} {
		w, f := watchOn(t, map[string]watchReply{"/repos/octo/app/pulls/7": {body: tc.body}})
		got, err := w.Pull(context.Background(), 7)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := tc.want
		want.Number, want.HeadSHA, want.HeadRef, want.BaseRef = 7, headSHA, "qory/wi_1", "main"
		if got.Number != want.Number || got.State != want.State || got.Merged != want.Merged || got.Draft != want.Draft || got.HeadSHA != want.HeadSHA || got.HeadRef != want.HeadRef || got.BaseRef != want.BaseRef || got.MergeCommitSHA != want.MergeCommitSHA {
			t.Errorf("%s: %+v, want %+v", tc.name, got, want)
		}
		if (got.Mergeable == nil) != (want.Mergeable == nil) || (got.Mergeable != nil && *got.Mergeable != *want.Mergeable) {
			t.Errorf("%s: mergeable %v, want %v", tc.name, got.Mergeable, want.Mergeable)
		}
		if f.auth[0] != "Bearer "+fakeToken {
			t.Errorf("%s: Authorization %q", tc.name, f.auth[0])
		}
	}
}

// TestPullFailsOnAnAnswerItCannotUseAndOnAGonePullRequest: an answer without a head
// commit is unreadable; GitHub's 404 is [Gone]; neither error has the token.
func TestPullFailsOnAnAnswerItCannotUseAndOnAGonePullRequest(t *testing.T) {
	w, _ := watchOn(t, map[string]watchReply{"/repos/octo/app/pulls/7": {body: `{"number":7,"state":"open","head":{"ref":"x"},"base":{"ref":"main"}}`}})
	if _, err := w.Pull(context.Background(), 7); err == nil || !strings.Contains(err.Error(), "no head commit") {
		t.Errorf("no head commit: %v", err)
	}
	if _, err := w.Pull(context.Background(), 8); !Gone(err) || strings.Contains(err.Error(), fakeToken) {
		t.Errorf("a gone pull request: %v", err)
	}
}

// TestBranchTipReadsTheRefOfTheBranch: the tip is read from GET
// /repos/{owner}/{repo}/git/ref/heads/{branch}, each part of the branch escaped, its
// slashes kept.
func TestBranchTipReadsTheRefOfTheBranch(t *testing.T) {
	ref := fmt.Sprintf(`{"ref":"refs/heads/release/1.0","object":{"sha":%q,"type":"commit"}}`, baseSHA)
	w, f := watchOn(t, map[string]watchReply{
		"/repos/octo/app/git/ref/heads/release/1.0": {body: ref},
		"/repos/octo/app/git/ref/heads/fix%231":     {body: ref},
	})
	for _, branch := range []string{"release/1.0", "fix#1"} {
		if got, err := w.BranchTip(context.Background(), branch); err != nil || got != baseSHA {
			t.Errorf("%s: %q, %v (asked %v)", branch, got, err, f.asked)
		}
	}
	if _, err := w.BranchTip(context.Background(), "gone"); !Gone(err) {
		t.Errorf("a gone branch: %v", err)
	}
	if _, err := w.BranchTip(context.Background(), "a//b"); err == nil {
		t.Error("a branch with an empty part is read")
	}
}

// TestBehindReadsBehindByOfTheCompare: behind_by is read from GET
// /repos/{owner}/{repo}/compare/{base}...{head}; a commit id that is not one is refused
// before any request.
func TestBehindReadsBehindByOfTheCompare(t *testing.T) {
	w, f := watchOn(t, map[string]watchReply{
		"/repos/octo/app/compare/" + baseSHA + "..." + headSHA + "?per_page=1": {body: `{"status":"diverged","ahead_by":2,"behind_by":3}`},
	})
	if got, err := w.Behind(context.Background(), baseSHA, headSHA); err != nil || got != 3 {
		t.Errorf("%d, %v", got, err)
	}
	if _, err := w.Behind(context.Background(), "main", headSHA); err == nil || len(f.asked) != 1 {
		t.Errorf("a branch name for a commit: %v, %d requests", err, len(f.asked))
	}
}

// checksOf is the check runs of a commit as GitHub lists them: each run is
// name:status:conclusion.
func checksOf(runs ...string) string {
	var out []map[string]any
	for _, r := range runs {
		p := strings.Split(r, ":")
		run := map[string]any{"id": 501, "name": p[0], "status": p[1], "conclusion": nil, "app": map[string]any{"slug": "github-actions"}}
		if p[2] != "" {
			run["conclusion"] = p[2]
		}
		out = append(out, run)
	}
	b, _ := json.Marshal(map[string]any{"total_count": len(out), "check_runs": out})
	return string(b)
}

// statusOf is the combined status of a commit as GitHub answers it: each status is
// context:state. Its state is pending when there is none, as GitHub's is.
func statusOf(statuses ...string) string {
	out := []map[string]any{}
	for _, s := range statuses {
		c, state, _ := strings.Cut(s, ":")
		out = append(out, map[string]any{"context": c, "state": state})
	}
	b, _ := json.Marshal(map[string]any{"state": "pending", "total_count": len(out), "statuses": out})
	return string(b)
}

var (
	runsPath   = "/repos/octo/app/commits/" + headSHA + "/check-runs?filter=latest&per_page=100"
	statusPath = "/repos/octo/app/commits/" + headSHA + "/status?per_page=100"
)

// failedNames are the names of the failed checks of c.
func failedNames(c ChecksRead) []string {
	var out []string
	for _, f := range c.Failed {
		out = append(out, f.Name)
	}
	return out
}

// TestChecksIsFailedPendingPassedOrNone: each conclusion and each status state gives
// the outcome of the rules, and Failed lists the failed ones, runs first. Running is set
// for a run queued or in progress, or a pending status, also beside a failure.
func TestChecksIsFailedPendingPassedOrNone(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runs     []string
		statuses []string
		want     string
		failed   []string
	}{
		{"nothing", nil, nil, ChecksNone, nil},
		{"a run that succeeded", []string{"build:completed:success"}, nil, ChecksPassed, nil},
		{"failure", []string{"build:completed:failure", "lint:completed:success"}, nil, ChecksFailed, []string{"build"}},
		{"timed_out", []string{"build:completed:timed_out"}, nil, ChecksFailed, []string{"build"}},
		{"startup_failure", []string{"build:completed:startup_failure"}, nil, ChecksFailed, []string{"build"}},
		{"cancelled", []string{"build:completed:cancelled"}, nil, ChecksPassed, nil},
		{"action_required", []string{"build:completed:action_required"}, nil, ChecksPassed, nil},
		{"neutral", []string{"build:completed:neutral"}, nil, ChecksPassed, nil},
		{"skipped", []string{"build:completed:skipped"}, nil, ChecksPassed, nil},
		{"stale", []string{"build:completed:stale"}, nil, ChecksPassed, nil},
		{"queued", []string{"build:queued:", "lint:completed:success"}, nil, ChecksPending, nil},
		{"in progress", []string{"build:in_progress:"}, nil, ChecksPending, nil},
		{"a failure beside a run in progress", []string{"build:in_progress:", "lint:completed:failure"}, nil, ChecksFailed, []string{"lint"}},
		{"a status that succeeded", nil, []string{"ci/ext:success"}, ChecksPassed, nil},
		{"a status failure", []string{"build:completed:success"}, []string{"ci/ext:failure"}, ChecksFailed, []string{"ci/ext"}},
		{"a status error", nil, []string{"ci/ext:error"}, ChecksFailed, []string{"ci/ext"}},
		{"a pending status beside runs that passed", []string{"build:completed:success"}, []string{"ci/ext:pending"}, ChecksPending, nil},
		{"runs first, then statuses", []string{"build:completed:failure"}, []string{"ci/ext:error", "ci/ok:success"}, ChecksFailed, []string{"build", "ci/ext"}},
	} {
		w, _ := watchOn(t, map[string]watchReply{runsPath: {body: checksOf(tc.runs...)}, statusPath: {body: statusOf(tc.statuses...)}})
		got, err := w.Checks(context.Background(), headSHA)
		if err != nil || got.State != tc.want || !slices.Equal(failedNames(got), tc.failed) || !got.StatusesRead {
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
		running := slices.Contains([]string{"queued", "in progress", "a failure beside a run in progress", "a pending status beside runs that passed"}, tc.name)
		if got.Running != running {
			t.Errorf("%s: running is %t, want %t", tc.name, got.Running, running)
		}
	}
}

// TestChecksListsTheEndedChecks: Ended has each check that ended and did not fail, runs
// first: passed for a success, and no result for any other conclusion or state.
func TestChecksListsTheEndedChecks(t *testing.T) {
	w, _ := watchOn(t, map[string]watchReply{
		runsPath: {body: checksOf("build:completed:success", "a:completed:skipped", "b:completed:neutral", "c:completed:cancelled", "d:completed:stale",
			"e:completed:action_required", "f:completed:another", "lint:completed:failure", "test:in_progress:")},
		statusPath: {body: statusOf("ci/a:success", "ci/b:pending", "ci/c:error", "ci/d:another")},
	})
	got, err := w.Checks(context.Background(), headSHA)
	want := []contracts.EventCheck{{Name: "build", State: "passed"}, {Name: "a", State: "no_result"}, {Name: "b", State: "no_result"}, {Name: "c", State: "no_result"},
		{Name: "d", State: "no_result"}, {Name: "e", State: "no_result"}, {Name: "f", State: "no_result"}, {Name: "ci/a", State: "passed"}, {Name: "ci/d", State: "no_result"}}
	if err != nil || !slices.Equal(got.Ended, want) {
		t.Errorf("%+v, %v", got.Ended, err)
	}
}

// TestChecksReadsEveryPageOfTheRunsAndOfTheStatuses: a failed run on the second page of
// the runs, and a failed status on the second page of the statuses, count. The run has
// its id and its App, and the status its name alone.
func TestChecksReadsEveryPageOfTheRunsAndOfTheStatuses(t *testing.T) {
	w, _ := watchOn(t, map[string]watchReply{
		runsPath:               {body: checksOf("build:completed:success"), next: runsPath + "&page=2"},
		runsPath + "&page=2":   {body: checksOf("lint:completed:failure")},
		statusPath:             {body: statusOf("ci/a:success"), next: statusPath + "&page=2"},
		statusPath + "&page=2": {body: statusOf("ci/b:failure")},
	})
	got, err := w.Checks(context.Background(), headSHA)
	if err != nil || got.State != ChecksFailed || !slices.Equal(got.Failed, []FailedCheck{{Name: "lint", ID: 501, App: "github-actions"}, {Name: "ci/b"}}) {
		t.Errorf("%+v, %v", got, err)
	}
}

// TestChecksWithoutStatusesComeFromTheRunsAlone: a token without commit statuses never
// reads them, and a 403 to the status read is taken the same way; StatusesRead is false.
func TestChecksWithoutStatusesComeFromTheRunsAlone(t *testing.T) {
	w, f := watchOn(t, map[string]watchReply{runsPath: {body: checksOf("build:completed:success")}, statusPath: {body: statusOf("ci/ext:failure")}})
	w.Token.Statuses = false
	got, err := w.Checks(context.Background(), headSHA)
	if err != nil || got.State != ChecksPassed || got.StatusesRead || slices.Contains(f.asked, statusPath) {
		t.Errorf("no statuses permission: %+v, %v, asked %v", got, err, f.asked)
	}
	w, _ = watchOn(t, map[string]watchReply{runsPath: {body: checksOf("build:completed:success")}, statusPath: {status: 403, body: `{"message":"Resource not accessible by integration"}`}})
	got, err = w.Checks(context.Background(), headSHA)
	if err != nil || got.State != ChecksPassed || got.StatusesRead {
		t.Errorf("a 403 to the statuses: %+v, %v", got, err)
	}
	w, _ = watchOn(t, map[string]watchReply{runsPath: {body: checksOf("build:completed:success")}, statusPath: {status: 500, body: `{"message":"Server Error"}`}})
	if _, err := w.Checks(context.Background(), headSHA); err == nil {
		t.Error("a 500 to the statuses is no error")
	}
}

// TestCommentsReadsTheConversationTheLinesAndTheReviewsSince: the three lists are read
// with since, oldest first across them; a comment created before since and edited after
// it, and a review not submitted, are left out; a comment with no user is ghost's; a
// review's state is in lower case.
func TestCommentsReadsTheConversationTheLinesAndTheReviewsSince(t *testing.T) {
	since := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const q = "?per_page=100&since=2026-12-01T10%3A00%3A00Z"
	w, f := watchOn(t, map[string]watchReply{
		"/repos/octo/app/issues/7/comments" + q: {body: `[
			{"node_id":"IC_old","user":{"login":"dana"},"body":"edited","html_url":"https://github.com/octo/app/pull/7#issuecomment-1","created_at":"2026-11-30T09:00:00Z","updated_at":"2026-12-01T11:00:00Z"},
			{"node_id":"IC_1","user":{"login":"dana"},"body":"please rebase","html_url":"https://github.com/octo/app/pull/7#issuecomment-2","created_at":"2026-12-01T10:05:00Z"}
		]`, next: "/repos/octo/app/issues/7/comments" + q + "&page=2"},
		"/repos/octo/app/issues/7/comments" + q + "&page=2": {body: `[
			{"node_id":"IC_2","user":null,"body":null,"html_url":"https://github.com/octo/app/pull/7#issuecomment-3","created_at":"2026-12-01T10:30:00Z"}
		]`},
		"/repos/octo/app/pulls/7/comments" + q: {body: `[
			{"node_id":"PRRC_1","user":{"login":"sam"},"body":"typo here","html_url":"https://github.com/octo/app/pull/7#discussion_r1","created_at":"2026-12-01T10:10:00Z"}
		]`},
		"/repos/octo/app/pulls/7/reviews?per_page=100": {body: `[
			{"node_id":"PRR_old","user":{"login":"sam"},"body":"","state":"COMMENTED","html_url":"https://github.com/octo/app/pull/7#pullrequestreview-0","submitted_at":"2026-11-30T08:00:00Z"},
			{"node_id":"PRR_1","user":{"login":"sam"},"body":"","state":"APPROVED","html_url":"https://github.com/octo/app/pull/7#pullrequestreview-1","submitted_at":"2026-12-01T10:20:00Z"},
			{"node_id":"PRR_draft","user":{"login":"sam"},"body":"later","state":"PENDING","html_url":"https://github.com/octo/app/pull/7#pullrequestreview-2"}
		]`},
	})
	got, err := w.Comments(context.Background(), 7, since)
	if err != nil {
		t.Fatalf("%v (asked %v)", err, f.asked)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.NodeID)
	}
	if want := []string{"IC_1", "PRRC_1", "PRR_1", "IC_2"}; !slices.Equal(ids, want) {
		t.Fatalf("%v, want %v", ids, want)
	}
	if c := got[0]; c.Kind != CommentOnIssue || c.Author != "dana" || c.Body != "please rebase" || c.URL != "https://github.com/octo/app/pull/7#issuecomment-2" || !c.At.Equal(since.Add(5*time.Minute)) || c.ReviewState != "" {
		t.Errorf("issue comment: %+v", c)
	}
	if c := got[1]; c.Kind != CommentOnLine || c.Author != "sam" || c.Body != "typo here" {
		t.Errorf("review comment: %+v", c)
	}
	if c := got[2]; c.Kind != CommentReview || c.ReviewState != "approved" || c.Body != "" || !c.At.Equal(since.Add(20*time.Minute)) {
		t.Errorf("review: %+v", c)
	}
	if c := got[3]; c.Author != "ghost" || c.Body != "" {
		t.Errorf("a comment with no user: %+v", c)
	}
}

// TestCommentsWithAZeroSinceReadAllAndAnEntryWithoutANodeIDFails: a zero since sends no
// since; an entry GitHub answers without node_id makes the read fail.
func TestCommentsWithAZeroSinceReadAllAndAnEntryWithoutANodeIDFails(t *testing.T) {
	w, _ := watchOn(t, map[string]watchReply{
		"/repos/octo/app/issues/7/comments?per_page=100": {body: `[{"node_id":"IC_1","user":{"login":"dana"},"body":"hi","html_url":"https://github.com/octo/app/pull/7#issuecomment-1","created_at":"2020-01-01T00:00:00Z"}]`},
		"/repos/octo/app/pulls/7/comments?per_page=100":  {body: `[]`},
		"/repos/octo/app/pulls/7/reviews?per_page=100":   {body: `[]`},
	})
	if got, err := w.Comments(context.Background(), 7, time.Time{}); err != nil || len(got) != 1 {
		t.Errorf("%+v, %v", got, err)
	}
	w, _ = watchOn(t, map[string]watchReply{
		"/repos/octo/app/issues/7/comments?per_page=100": {body: `[{"user":{"login":"dana"},"body":"hi","html_url":"https://github.com/octo/app/pull/7#issuecomment-1","created_at":"2020-01-01T00:00:00Z"}]`},
	})
	if _, err := w.Comments(context.Background(), 7, time.Time{}); err == nil || !strings.Contains(err.Error(), "no node_id") {
		t.Errorf("an entry without node_id: %v", err)
	}
}

// TestAWatchReadsErrorNeverHasTheToken: GitHub's message that echoes the token does not
// reach the error.
func TestAWatchReadsErrorNeverHasTheToken(t *testing.T) {
	w, _ := watchOn(t, map[string]watchReply{"/repos/octo/app/pulls/7": {status: 400, body: `{"message":"bad token ` + fakeToken + `"}`}})
	if _, err := w.Pull(context.Background(), 7); err == nil || strings.Contains(err.Error(), fakeToken) {
		t.Errorf("%v", err)
	}
}

// fakeMints is GitHub's API for [WatchTokens.Mint]: the installation's check, and the
// mints, answered in turn from answers, the last one again once they run out. It records
// the permissions each mint asks for.
type fakeMints struct {
	answers []watchReply
	mu      sync.Mutex
	asked   []map[string]string
	ids     [][]int64
}

func (f *fakeMints) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		io.WriteString(w, `{"id":42,"account":{"login":"octo"}}`)
		return
	}
	var body struct {
		Permissions   map[string]string `json:"permissions"`
		RepositoryIDs []int64           `json:"repository_ids"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	f.asked = append(f.asked, body.Permissions)
	f.ids = append(f.ids, body.RepositoryIDs)
	a := f.answers[min(len(f.asked), len(f.answers))-1]
	w.WriteHeader(a.status)
	io.WriteString(w, a.body)
}

// mintAnswer is GitHub's 201 to a mint, listing permissions, or none when it is "".
func mintAnswer(permissions string) watchReply {
	body := `{"token":"` + fakeToken + `","expires_at":"2026-12-08T13:00:00Z"`
	if permissions != "" {
		body += `,"permissions":` + permissions
	}
	return watchReply{status: 201, body: body + "}"}
}

const notGranted = `{"message":"The permissions requested are not granted to this installation."}`

// mintsOn serves answers and returns [WatchTokens] on them with a clock the test moves,
// and the lines it logs.
func mintsOn(t *testing.T, answers ...watchReply) (*WatchTokens, *fakeMints, *time.Time, *[]string) {
	t.Helper()
	f := &fakeMints{answers: answers}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var logged []string
	m := &WatchTokens{
		Client: Client{API: srv.URL, Now: func() time.Time { return now }},
		AppID:  appID,
		Key:    key(t),
		Logf:   func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) },
	}
	return m, f, &now, &logged
}

// TestAWatchTokenReadsEverythingTheReadsNeed: the mint asks for the six permissions,
// all read, for the repository by id; an answer that lists statuses, or no permission,
// mints a token that reads commit statuses, and nothing is logged.
func TestAWatchTokenReadsEverythingTheReadsNeed(t *testing.T) {
	all := `{"pull_requests":"read","checks":"read","contents":"read","metadata":"read","issues":"read","statuses":"read"}`
	for _, answer := range []watchReply{mintAnswer(all), mintAnswer("")} {
		m, f, _, logged := mintsOn(t, answer)
		tok, err := m.Mint(context.Background(), 42, 1001)
		if err != nil || !tok.Statuses || tok.Token != fakeToken || len(f.asked) != 1 || len(*logged) != 0 {
			t.Fatalf("%+v, %v, %d mints, logged %v", tok, err, len(f.asked), *logged)
		}
		want := map[string]string{"pull_requests": "read", "checks": "read", "contents": "read", "metadata": "read", "issues": "read", "statuses": "read"}
		if fmt.Sprint(f.asked[0]) != fmt.Sprint(want) || !slices.Equal(f.ids[0], []int64{1001}) {
			t.Errorf("asked for %v on %v", f.asked[0], f.ids[0])
		}
	}
}

// TestAWatchTokenFallsBackToOneWithoutStatuses: a 422 to the mint mints again without
// statuses; an answer whose permissions lack statuses is the token, without a second
// mint. Either token reads no commit status, and the line for the operator is logged.
func TestAWatchTokenFallsBackToOneWithoutStatuses(t *testing.T) {
	without := `{"pull_requests":"read","checks":"read","contents":"read","metadata":"read","issues":"read"}`
	want := "Add the Commit statuses permission (read) to the App on GitHub, and have the owner of installation 42 approve it; until then, a failed commit status there sends no event."
	m, f, _, logged := mintsOn(t, watchReply{status: 422, body: notGranted}, mintAnswer(without))
	tok, err := m.Mint(context.Background(), 42, 1001)
	if err != nil || tok.Statuses || tok.Token != fakeToken || len(f.asked) != 2 {
		t.Fatalf("a 422: %+v, %v, %d mints", tok, err, len(f.asked))
	}
	if _, ok := f.asked[1]["statuses"]; ok || f.asked[1]["issues"] != "read" || len(f.asked[1]) != 5 {
		t.Errorf("a 422: the second mint asks for %v", f.asked[1])
	}
	if !slices.Equal(*logged, []string{want}) {
		t.Errorf("a 422: logged %q", *logged)
	}

	m, f, _, logged = mintsOn(t, mintAnswer(without))
	tok, err = m.Mint(context.Background(), 42, 1001)
	if err != nil || tok.Statuses || tok.Token != fakeToken || len(f.asked) != 1 {
		t.Fatalf("a reduced answer: %+v, %v, %d mints", tok, err, len(f.asked))
	}
	if !slices.Equal(*logged, []string{want}) {
		t.Errorf("a reduced answer: logged %q", *logged)
	}
}

// TestTheStatusesLineIsLoggedOnceADayPerInstallation: a second fallback within a day
// logs nothing; one a day later logs again; another installation logs a line for it.
func TestTheStatusesLineIsLoggedOnceADayPerInstallation(t *testing.T) {
	m, _, now, logged := mintsOn(t, watchReply{status: 422, body: notGranted}, mintAnswer(""), watchReply{status: 422, body: notGranted}, mintAnswer(""), watchReply{status: 422, body: notGranted}, mintAnswer(""), watchReply{status: 422, body: notGranted}, mintAnswer(""))
	mint := func(installation int64) {
		t.Helper()
		if _, err := m.Mint(context.Background(), installation, 1001); err != nil {
			t.Fatal(err)
		}
	}
	mint(42)
	*now = now.Add(23 * time.Hour)
	mint(42)
	if len(*logged) != 1 {
		t.Fatalf("within a day: %q", *logged)
	}
	mint(43)
	*now = now.Add(time.Hour)
	mint(42)
	if len(*logged) != 3 || !strings.Contains((*logged)[1], "installation 43") || !strings.Contains((*logged)[2], "installation 42") {
		t.Errorf("%q", *logged)
	}
}

// TestAWatchTokenFailsWithoutAFallbackWhenGitHubRefusesForAnotherReason: a second 422,
// as for a repository the installation does not reach, is the error and logs nothing; a
// 403 or a 500 to the first mint is the error without a second mint.
func TestAWatchTokenFailsWithoutAFallbackWhenGitHubRefusesForAnotherReason(t *testing.T) {
	m, f, _, logged := mintsOn(t, watchReply{status: 422, body: notGranted})
	if _, err := m.Mint(context.Background(), 42, 1001); err == nil || len(f.asked) != 2 || len(*logged) != 0 {
		t.Errorf("two 422s: %v, %d mints, logged %q", err, len(f.asked), *logged)
	}
	for _, status := range []int{403, 500} {
		m, f, _, logged = mintsOn(t, watchReply{status: status, body: `{"message":"no"}`})
		if _, err := m.Mint(context.Background(), 42, 1001); err == nil || len(f.asked) != 1 || len(*logged) != 0 {
			t.Errorf("%d: %v, %d mints, logged %q", status, err, len(f.asked), *logged)
		}
	}
}
