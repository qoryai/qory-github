package github

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qoryai/integrations/contracts"
)

// PullRead is a pull request as [Watch.Pull] reads it from GitHub, GET
// /repos/{owner}/{repo}/pulls/{number}.
type PullRead struct {
	Number int
	// State is GitHub's state: open or closed. A merged pull request is closed and Merged.
	State  string
	Merged bool
	Draft  bool
	// Mergeable is GitHub's mergeable: false for a pull request whose head conflicts with
	// its base, and nil while GitHub has not computed it yet.
	Mergeable *bool
	// HeadSHA is the commit the head branch is at, HeadRef the head branch, and BaseRef the
	// base branch.
	HeadSHA, HeadRef, BaseRef string
	// MergeCommitSHA is the commit that merged the pull request into its base branch: the
	// merge commit, or the commit of a squash or the last commit of a rebase. It is empty
	// unless Merged.
	MergeCommitSHA string
}

// The outcomes of the checks of a commit, see [ChecksRead].
const (
	// ChecksFailed is a commit with a check run that ended failure, timed_out or
	// startup_failure, or a commit status failure or error.
	ChecksFailed = "failed"
	// ChecksPending is a commit with no failed check, and a check run that is not
	// completed or a commit status that is pending.
	ChecksPending = "pending"
	// ChecksPassed is a commit whose check runs all completed and whose commit statuses
	// all succeeded, none failed.
	ChecksPassed = "passed"
	// ChecksNone is a commit with no check run and no commit status.
	ChecksNone = "none"
)

// ChecksRead is the outcome of the checks of a commit, as [Watch.Checks] reads it.
type ChecksRead struct {
	// State is [ChecksFailed], [ChecksPending], [ChecksPassed] or [ChecksNone].
	State string
	// Failed are the failed check runs, then the failed commit statuses, in GitHub's
	// order; empty unless State is [ChecksFailed].
	Failed []FailedCheck
	// Ended are the check runs, then the commit statuses, that ended and did not fail, in
	// GitHub's order, whatever State is: [contracts.EventCheckPassed] for a success, and
	// [contracts.EventCheckNoResult] for any other end, such as skipped, neutral or
	// cancelled.
	Ended []contracts.EventCheck
	// Running is whether a check run is queued or in progress, or a commit status is
	// pending, whatever State is: a check can fail while others still run.
	Running bool
	// StatusesRead is false when the token cannot read commit statuses, so State comes
	// from the check runs alone.
	StatusesRead bool
}

// The kinds of a [CommentRead].
const (
	// CommentOnIssue is a comment in the pull request's conversation.
	CommentOnIssue = "issue_comment"
	// CommentOnLine is a review comment on a line of the pull request's changes.
	CommentOnLine = "review_comment"
	// CommentReview is a submitted review.
	CommentReview = "review"
)

// CommentRead is a comment or a review on a pull request, as [Watch.Comments] reads it.
type CommentRead struct {
	// Kind is [CommentOnIssue], [CommentOnLine] or [CommentReview].
	Kind string
	// NodeID is GitHub's node_id of the comment or the review.
	NodeID string
	// Author is the author's login, or ghost when GitHub has no user for it, as for a
	// deleted account, and Bot whether the author is a bot.
	Author string
	Bot    bool
	// Body is the text as written, empty when GitHub has none.
	Body string
	// URL is GitHub's html_url of the comment or the review.
	URL string
	// At is when the comment was created or the review submitted.
	At time.Time
	// ReviewState is a review's state in lower case: approved, changes_requested,
	// commented or dismissed. It is empty for a comment.
	ReviewState string
}

// WatchToken is an installation token for one repository that reads what [Watch]
// reads, and whether it reads commit statuses: an installation that has not accepted the
// App's Commit statuses permission gets a token without it.
type WatchToken struct {
	InstallationToken
	Statuses bool
}

// watchPermissions are the permissions of a watch token, all read: the pull request,
// its checks and commit statuses, its comments, which are issue comments, and the
// repository's branches and commits.
var watchPermissions = map[string]string{"pull_requests": "read", "checks": "read", "contents": "read", "metadata": "read", "issues": "read", "statuses": "read"}

// statusesNoticeEvery is how often [WatchTokens] logs, per installation, that commit
// statuses are not read.
const statusesNoticeEvery = 24 * time.Hour

// WatchTokens mints [WatchToken]s for the installations of the App, and logs at most
// once a day per installation that its token reads no commit status. Keep one for the
// whole process, so the log is once a day; the zero value with Client, AppID and Key set
// is ready to use.
type WatchTokens struct {
	// Client reaches GitHub's API; its Now is the clock of the once-a-day log too.
	Client Client
	// AppID is the App's numeric id or its client id, and Key its private key.
	AppID string
	Key   *rsa.PrivateKey
	// Logf logs the line about commit statuses; nil is log.Printf.
	Logf func(format string, args ...any)

	mu sync.Mutex
	// noticed is when the line was last logged, per installation.
	noticed map[int64]time.Time
}

// Mint requests from GitHub a token for the installation installation, limited to the
// repository whose id is repository, with pull_requests, checks, contents, metadata,
// issues and statuses, all read. The installation is checked with GitHub first, as
// [Client.MintInstallationToken] checks it.
//
// GitHub answers 422 to a mint with a permission the installation has not accepted, and
// may instead mint a token without it. When the answer lists permissions without
// statuses, Mint returns that token with Statuses false. When GitHub answers 422, Mint
// mints again without statuses, and the token's Statuses is false; a second 422 is the
// error, as for a repository the installation does not reach, and nothing is logged.
// For a token without statuses, Mint logs a line for the operator, at most once a day per
// installation. An answer that lists no permission is taken as one with statuses. It
// keeps no token.
func (m *WatchTokens) Mint(ctx context.Context, installation, repository int64) (WatchToken, error) {
	if err := CheckAPIURL(m.Client.base()); err != nil {
		return WatchToken{}, err
	}
	if !appIDShape.MatchString(m.AppID) {
		return WatchToken{}, errors.New("the App id is not an id, 1 to 64 letters, digits or dots")
	}
	if m.Key == nil {
		return WatchToken{}, errors.New("no private key")
	}
	if installation <= 0 {
		return WatchToken{}, errors.New("no installation; an installation token is one installation's")
	}
	if repository <= 0 {
		return WatchToken{}, errors.New("a repository's id is not one")
	}
	req := Request{AppID: m.AppID, Key: m.Key, InstallationID: installation, RepositoryIDs: []int64{repository}, Permissions: watchPermissions}
	t, err := m.Client.mintFor(ctx, req)
	var answered *answerError
	switch {
	case err == nil && (t.Permissions == nil || t.Permissions["statuses"] != ""):
		return WatchToken{InstallationToken: t, Statuses: true}, nil
	case err == nil:
		m.notice(installation)
		return WatchToken{InstallationToken: t}, nil
	case !(errors.As(err, &answered) && answered.status == http.StatusUnprocessableEntity):
		return WatchToken{}, err
	}
	req.Permissions = map[string]string{}
	for name, level := range watchPermissions {
		if name != "statuses" {
			req.Permissions[name] = level
		}
	}
	if t, err = m.Client.mintFor(ctx, req); err != nil {
		return WatchToken{}, err
	}
	m.notice(installation)
	return WatchToken{InstallationToken: t}, nil
}

// notice logs that the installation's commit statuses are not read, unless it did less
// than a day ago.
func (m *WatchTokens) notice(installation int64) {
	now := time.Now
	if m.Client.Now != nil {
		now = m.Client.Now
	}
	at := now()
	m.mu.Lock()
	last, ok := m.noticed[installation]
	if ok && at.Sub(last) < statusesNoticeEvery {
		m.mu.Unlock()
		return
	}
	if m.noticed == nil {
		m.noticed = map[int64]time.Time{}
	}
	m.noticed[installation] = at
	m.mu.Unlock()
	logf := log.Printf
	if m.Logf != nil {
		logf = m.Logf
	}
	logf("Add the Commit statuses permission (read) to the App on GitHub, and have the owner of installation %d approve it; until then, a failed commit status there sends no event.", installation)
}

// Watch reads, with a [WatchToken], what the adapter watches on a pull request it
// opened in Repository. Each request is paced by Pacer, the installation's, or by a new
// [Pacer] when it is nil, and is a listing's request, see [Pacer], when Listing is set,
// as for the periodic check. Each error begins with what was read, never contains the
// token, and is GitHub's answer when GitHub answered with another status than the read
// takes: [Gone], [Unauthorized] and [AnswerOf] read it. No read follows a redirect.
type Watch struct {
	Client     Client
	Pacer      *Pacer
	Token      WatchToken
	Repository Repository
	Listing    bool
}

// maxWatchPages is the most pages a list of [Watch] reads, 100 entries each: a pull
// request with more check runs on one commit, or more comments in one sweep, fails.
const maxWatchPages = 100

// repoPath is the path of the repository in GitHub's API, or an error that begins with
// what when Repository is not owner/name.
func (w Watch) repoPath(what string) (string, error) {
	r := w.Repository
	if !ownerShape.MatchString(r.Owner) || !nameShape.MatchString(r.Name) || r.Name == "." || r.Name == ".." {
		return "", errors.New(what + ": the repository is not owner/name")
	}
	return "/repos/" + r.String(), nil
}

// read sends one GET and returns GitHub's answer whatever its status.
func (w Watch) read(ctx context.Context, what, path string) (*apiReply, error) {
	a, err := w.Client.send(ctx, w.Pacer, w.Listing, what, http.MethodGet, path, w.Token.Token, nil)
	return a, Scrubbed(err, w.Token.Token)
}

// readOne reads the object at path into out, which GitHub must answer 200.
func (w Watch) readOne(ctx context.Context, what, path string, out any) error {
	a, err := w.read(ctx, what, path)
	if err != nil {
		return err
	}
	if a.status != http.StatusOK {
		return Scrubbed(a.err(what), w.Token.Token)
	}
	if err := json.Unmarshal(a.body, out); err != nil {
		return unreadable(a.status, what, err)
	}
	return nil
}

// readPages reads the list at path, a page at a time, from the first page to the last
// that GitHub's Link header links to, at most [maxWatchPages], and hands each page to page.
func readPages[T any](ctx context.Context, w Watch, what, path string, page func(T)) error {
	read := pages{what: what, max: maxWatchPages}
	for path != "" {
		if err := read.read(path); err != nil {
			return err
		}
		var got T
		next, err := w.Client.get(ctx, w.Pacer, w.Listing, what, path, w.Token.Token, &got)
		if err != nil {
			return Scrubbed(err, w.Token.Token)
		}
		page(got)
		path = next
	}
	return nil
}

// Pull reads the pull request number, GET /repos/{owner}/{repo}/pulls/{number}: its
// state, whether it is merged and a draft, mergeable, its head commit and branch, its
// base branch, and the commit that merged it. GitHub's mergeable_state is not read: GitHub
// does not document its values. merge_commit_sha is read only for a merged pull request:
// before the merge, GitHub sets it to a test merge commit.
func (w Watch) Pull(ctx context.Context, number int) (PullRead, error) {
	const what = "reading the pull request"
	repo, err := w.repoPath(what)
	if err != nil {
		return PullRead{}, err
	}
	if number <= 0 {
		return PullRead{}, errors.New(what + ": the number is not one")
	}
	var got struct {
		Number    int    `json:"number"`
		State     string `json:"state"`
		Draft     bool   `json:"draft"`
		Merged    bool   `json:"merged"`
		Mergeable *bool  `json:"mergeable"`
		MergeSHA  string `json:"merge_commit_sha"`
		Head      struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := w.readOne(ctx, what, repo+"/pulls/"+strconv.Itoa(number), &got); err != nil {
		return PullRead{}, err
	}
	if got.Number != number || (got.State != "open" && got.State != "closed") || !shaShape.MatchString(got.Head.SHA) || got.Head.Ref == "" || got.Base.Ref == "" {
		return PullRead{}, unreadableAt(http.StatusOK, what+": GitHub's answer has another number, no state, or no head commit, head branch or base branch", nil)
	}
	p := PullRead{Number: got.Number, State: got.State, Merged: got.Merged, Draft: got.Draft, Mergeable: got.Mergeable, HeadSHA: got.Head.SHA, HeadRef: got.Head.Ref, BaseRef: got.Base.Ref}
	if got.Merged && shaShape.MatchString(got.MergeSHA) {
		p.MergeCommitSHA = got.MergeSHA
	}
	return p, nil
}

// BranchTip reads the commit the branch is at, GET
// /repos/{owner}/{repo}/git/ref/heads/{branch}. A branch that does not exist is GitHub's
// 404, which [Gone] reads.
func (w Watch) BranchTip(ctx context.Context, branch string) (string, error) {
	const what = "reading the commit of a branch"
	repo, err := w.repoPath(what)
	if err != nil {
		return "", err
	}
	parts := strings.Split(branch, "/")
	for i, p := range parts {
		if p == "" {
			return "", errors.New(what + ": the branch is empty or has an empty part")
		}
		parts[i] = url.PathEscape(p)
	}
	var got struct {
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if err := w.readOne(ctx, what, repo+"/git/ref/heads/"+strings.Join(parts, "/"), &got); err != nil {
		return "", err
	}
	if got.Object.Type != "commit" || !shaShape.MatchString(got.Object.SHA) {
		return "", unreadableAt(http.StatusOK, what+": GitHub's answer has no commit", nil)
	}
	return got.Object.SHA, nil
}

// Behind reads how many commits the commit base has that the commit head lacks, GET
// /repos/{owner}/{repo}/compare/{base}...{head}, GitHub's behind_by: for a pull request,
// base is its base branch's tip and head its head commit.
func (w Watch) Behind(ctx context.Context, base, head string) (int, error) {
	const what = "comparing the pull request's head with its base"
	repo, err := w.repoPath(what)
	if err != nil {
		return 0, err
	}
	if !shaShape.MatchString(base) || !shaShape.MatchString(head) {
		return 0, errors.New(what + ": a commit's id is not one")
	}
	var got struct {
		BehindBy *int `json:"behind_by"`
	}
	// per_page=1 keeps GitHub's list of the commits short; behind_by counts them all.
	if err := w.readOne(ctx, what, repo+"/compare/"+base+"..."+head+"?per_page=1", &got); err != nil {
		return 0, err
	}
	if got.BehindBy == nil || *got.BehindBy < 0 {
		return 0, unreadableAt(http.StatusOK, what+": GitHub's answer has no behind_by", nil)
	}
	return *got.BehindBy, nil
}

// The conclusions of a completed check run that are a failure. Every other conclusion,
// such as cancelled, action_required, neutral, skipped or stale, is not.
var failedConclusions = []string{"failure", "timed_out", "startup_failure"}

// Checks reads the checks of the commit sha: its latest check runs, GET
// /repos/{owner}/{repo}/commits/{sha}/check-runs?filter=latest, and, when the token reads
// commit statuses, its combined status, GET /repos/{owner}/{repo}/commits/{sha}/status,
// which has the latest status of each context. The outcome is, in this order:
//   - [ChecksFailed] when a run's conclusion is failure, timed_out or startup_failure, or
//     a status is failure or error;
//   - [ChecksPending] when a run is not completed or a status is pending, so a commit
//     whose runs passed is pending while one of its statuses is;
//   - [ChecksPassed] when there is a run or a status;
//   - [ChecksNone] otherwise.
//
// Running is set when a run is not completed or a status is pending, whatever the
// outcome is. The check suites are not read: on each push, GitHub makes a suite for each
// App that may write checks, this App too, whether or not that App runs a check.
//
// When the token reads no commit status, or GitHub answers 403 to the combined status
// read, the outcome comes from the check runs alone and StatusesRead is false.
func (w Watch) Checks(ctx context.Context, sha string) (ChecksRead, error) {
	const (
		runs     = "reading the check runs of a commit"
		statuses = "reading the commit statuses of a commit"
	)
	repo, err := w.repoPath(runs)
	if err != nil {
		return ChecksRead{}, err
	}
	if !shaShape.MatchString(sha) {
		return ChecksRead{}, errors.New(runs + ": the commit's id is not one")
	}
	var failed []FailedCheck
	var ended []contracts.EventCheck
	var pending, some bool
	end := func(name string, passed bool) {
		state := contracts.EventCheckNoResult
		if passed {
			state = contracts.EventCheckPassed
		}
		ended = append(ended, contracts.EventCheck{Name: name, State: state})
	}
	type ghRuns struct {
		CheckRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			App        struct {
				Slug string `json:"slug"`
			} `json:"app"`
		} `json:"check_runs"`
	}
	err = readPages(ctx, w, runs, repo+"/commits/"+sha+"/check-runs?filter=latest&per_page=100", func(page ghRuns) {
		for _, r := range page.CheckRuns {
			some = true
			switch {
			case r.Status != "completed":
				pending = true
			case slices.Contains(failedConclusions, r.Conclusion):
				failed = append(failed, FailedCheck{Name: r.Name, ID: r.ID, App: r.App.Slug})
			default:
				end(r.Name, r.Conclusion == "success")
			}
		}
	})
	if err != nil {
		return ChecksRead{}, err
	}
	read := w.Token.Statuses
	if read {
		type ghStatus struct {
			Statuses []struct {
				Context string `json:"context"`
				State   string `json:"state"`
			} `json:"statuses"`
		}
		err = readPages(ctx, w, statuses, repo+"/commits/"+sha+"/status?per_page=100", func(page ghStatus) {
			// The combined state is pending for a commit with no status, so each status
			// is read instead.
			for _, s := range page.Statuses {
				some = true
				switch s.State {
				case "failure", "error":
					failed = append(failed, FailedCheck{Name: s.Context})
				case "pending":
					pending = true
				default:
					end(s.Context, s.State == "success")
				}
			}
		})
		var answered *answerError
		switch {
		case errors.As(err, &answered) && answered.status == http.StatusForbidden && !answered.limited:
			read = false
		case err != nil:
			return ChecksRead{}, err
		}
	}
	out := ChecksRead{State: ChecksNone, Ended: ended, Running: pending, StatusesRead: read}
	switch {
	case len(failed) > 0:
		out.State, out.Failed = ChecksFailed, failed
	case pending:
		out.State = ChecksPending
	case some:
		out.State = ChecksPassed
	}
	return out, nil
}

// ghWatchComment is a comment or a review as GitHub lists them on a pull request.
type ghWatchComment struct {
	NodeID      string  `json:"node_id"`
	User        *ghUser `json:"user"`
	Body        *string `json:"body"`
	HTMLURL     string  `json:"html_url"`
	CreatedAt   string  `json:"created_at"`
	SubmittedAt *string `json:"submitted_at"`
	State       string  `json:"state"`
}

// Comments reads the comments and reviews on the pull request number that were created
// or submitted at or after since, oldest first: the comments in its conversation, GET
// /repos/{owner}/{repo}/issues/{number}/comments?since=, the review comments on its
// lines, GET /repos/{owner}/{repo}/pulls/{number}/comments?since=, and its reviews, GET
// /repos/{owner}/{repo}/pulls/{number}/reviews. GitHub's since keeps what was updated
// since, so a comment created before since and edited after it is left out here; a
// review with no submitted_at, one not submitted yet, is left out too. A zero since
// reads them all.
func (w Watch) Comments(ctx context.Context, number int, since time.Time) ([]CommentRead, error) {
	const (
		issue   = "reading the comments of the pull request"
		lines   = "reading the review comments of the pull request"
		reviews = "reading the reviews of the pull request"
	)
	repo, err := w.repoPath(issue)
	if err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, errors.New(issue + ": the number is not one")
	}
	since = since.UTC().Truncate(time.Second)
	query := url.Values{"per_page": {"100"}}
	if !since.IsZero() {
		query.Set("since", since.Format(time.RFC3339))
	}
	n := strconv.Itoa(number)
	var out []CommentRead
	var bad error
	take := func(what, kind string) func([]ghWatchComment) {
		return func(page []ghWatchComment) {
			for _, c := range page {
				at := c.CreatedAt
				if kind == CommentReview {
					if c.SubmittedAt == nil {
						continue
					}
					at = *c.SubmittedAt
				}
				t, err := time.Parse(time.RFC3339, at)
				if err != nil || c.NodeID == "" || c.HTMLURL == "" {
					if bad == nil {
						bad = unreadableAt(http.StatusOK, what+": GitHub's answer has an entry with no node_id, no html_url or no time", nil)
					}
					continue
				}
				if t.Before(since) {
					continue
				}
				r := CommentRead{Kind: kind, NodeID: c.NodeID, Author: "ghost", URL: c.HTMLURL, At: t.UTC()}
				if c.User != nil && c.User.Login != "" {
					r.Author, r.Bot = c.User.Login, c.User.Type == "Bot"
				}
				if c.Body != nil {
					r.Body = *c.Body
				}
				if kind == CommentReview {
					r.ReviewState = strings.ToLower(c.State)
				}
				out = append(out, r)
			}
		}
	}
	for _, l := range []struct{ what, kind, path string }{
		{issue, CommentOnIssue, repo + "/issues/" + n + "/comments?" + query.Encode()},
		{lines, CommentOnLine, repo + "/pulls/" + n + "/comments?" + query.Encode()},
		{reviews, CommentReview, repo + "/pulls/" + n + "/reviews?per_page=100"},
	} {
		if err := readPages(ctx, w, l.what, l.path, take(l.what, l.kind)); err != nil {
			return nil, err
		}
		if bad != nil {
			return nil, bad
		}
	}
	slices.SortStableFunc(out, func(a, b CommentRead) int { return a.At.Compare(b.At) })
	return out, nil
}
