package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
)

// recheckAt is when a pull request whose mergeable GitHub had not computed is read
// again, counted from that read, and recheckEvery how often it is read after the last
// of them while mergeable is still not computed: GitHub computes it in the background.
var recheckAt = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second, 5 * time.Minute}

const recheckEvery = 15 * time.Minute

// rechecks are the pull requests read again in memory, see [Adapter.recheckSoon], and
// what stops them.
type rechecks struct {
	mu      sync.Mutex
	running map[string]*recheckRun
	stopped bool
	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	// at and every, when set, replace [recheckAt] and [recheckEvery], as in a test.
	at    []time.Duration
	every time.Duration
}

// recheckRun is one pull request's run of reads, see [Adapter.recheckSoon], and what
// stops it.
type recheckRun struct{ cancel context.CancelFunc }

// watchRepo is the repository of a delivery about a watched pull request: the
// installation the delivery came from, the repository's id, its collection ref, and its
// owner/name as the delivery has it.
type watchRepo struct {
	installation, id int64
	ref              string
	repo             github.Repository
}

// ghWatchRepo is a delivery's repository object.
type ghWatchRepo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

// watchRepoOf is the repository of the delivery d, whose repository object is r; ok is
// false when it names no repository's id or no owner/name.
func watchRepoOf(d Delivery, r ghWatchRepo) (watchRepo, bool) {
	owner, name, ok := strings.Cut(r.FullName, "/")
	ref := github.CollectionRef(r.ID)
	if !ok || owner == "" || name == "" || ref == "" || d.InstallationID <= 0 {
		return watchRepo{}, false
	}
	return watchRepo{installation: d.InstallationID, id: r.ID, ref: ref, repo: github.Repository{Owner: owner, Name: name}}, true
}

// watchToken is a token that reads what [github.Watch] reads in the repository whose id
// is repository, see [github.WatchTokens.Mint], kept as [Adapter.pullToken] keeps its
// token. The adapter's one [github.WatchTokens] logs at most once a day per installation
// that its tokens read no commit status.
func (a *Adapter) watchToken(ctx context.Context, installation, repository int64) (github.WatchToken, error) {
	key := strconv.FormatInt(installation, 10) + " " + strconv.FormatInt(repository, 10) + " watch"
	a.mu.Lock()
	t, ok := a.watchTokens[key]
	gen := a.generation(&a.gens, installation)
	if a.watchMint == nil {
		gh := a.GitHub
		gh.Checked = a.presence.installationSeen
		a.watchMint = &github.WatchTokens{Client: gh, AppID: a.AppID, Key: a.Key, Logf: func(format string, args ...any) {
			a.log().Warn(fmt.Sprintf(format, args...))
		}}
	}
	mint := a.watchMint
	a.mu.Unlock()
	if ok && time.Until(t.ExpiresAt) > tokenMargin {
		return t, nil
	}
	t, err := mint.Mint(ctx, installation, repository)
	if err != nil {
		return github.WatchToken{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gens[installation] != gen {
		return t, nil
	}
	if a.watchTokens == nil {
		a.watchTokens = map[string]github.WatchToken{}
	}
	a.watchTokens[key] = t
	return t, nil
}

// watchOf is what reads the repository t on GitHub for a webhook's delivery, with the
// installation's pacer.
func (a *Adapter) watchOf(ctx context.Context, t watchRepo) (github.Watch, error) {
	tok, err := a.watchToken(ctx, t.installation, t.id)
	if err != nil {
		return github.Watch{}, err
	}
	return github.Watch{Client: a.GitHub, Pacer: a.pacer(t.installation), Token: tok, Repository: t.repo}, nil
}

// checkLogsFor is the longest that the logs of one event's failed checks are read for, all
// together.
const checkLogsFor = 30 * time.Second

// checkLogs is the sender's logs hook: the log of each of checks, failed checks of the
// repository of the collection ref, "" for one that has none or cannot be read. The
// token that reads them, see [github.Client.MintLogToken], reads nothing else and is not
// kept. A refusal of it, or of a read with it, is logged and changes nothing else: the
// event is sent without the log.
func (a *Adapter) checkLogs(ctx context.Context, ref string, checks []github.FailedCheck) []string {
	out := make([]string, len(checks))
	if !slices.ContainsFunc(checks, github.FailedCheck.HasLog) {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, checkLogsFor)
	defer cancel()
	failed := func(err error, attrs ...any) {
		a.log().Info("the log of a failed check could not be read, so its work item event is sent without it",
			append(attrs, slog.String("collection", ref), slog.String("error", github.Scrubbed(err).Error()))...)
	}
	id, err := repositoryID(ref)
	if err != nil {
		failed(err)
		return out
	}
	installation, ok, err := reachOf(a.Store, ref)
	if err == nil && !ok {
		err = errors.New("no installation reaches the repository")
	}
	if err != nil {
		failed(err)
		return out
	}
	token, err := a.GitHub.MintLogToken(ctx, a.AppID, a.Key, installation, id)
	if err != nil {
		failed(err)
		return out
	}
	w := github.Watch{Client: a.GitHub, Pacer: a.pacer(installation), Repository: token.Repositories[id]}
	for i, c := range checks {
		if !c.HasLog() {
			continue
		}
		if out[i], err = w.FailedLog(ctx, token, c); err != nil {
			failed(err, slog.Int64("job", c.ID))
		}
	}
	return out
}

// watchFailed is err of a read for the repository t: GitHub's 401 drops the
// installation's tokens, and a refusal a retry does not change, a mint refused, an
// installation suspended or something gone, is [Permanent].
func (a *Adapter) watchFailed(t watchRepo, err error) error {
	err = a.forgetOn401(t.installation, err)
	if errors.Is(err, github.ErrMintRefused) || errors.Is(err, github.ErrSuspended) || github.Gone(err) {
		return Permanent(err)
	}
	return err
}

// pullRequest handles the pull_request event. Its opened, edited, reopened and
// synchronize send the pull request to Qory Apiary in changes seen, see
// [Adapter.seePull], which may watch a person's pull request from then on. Its opened,
// reopened, synchronize, closed, ready_for_review, converted_to_draft, and edited when
// its base branch changed, for a pull request serve watches, see [watchDraft] and
// [watchSeen], read the pull request and what goes with it, see [Adapter.recheckPull],
// and apply what they read, see [Adapter.applyRead]; so does any of the four for a
// pull request watched from then on. The read of a watched pull request is made even
// when changes seen fails. A pull request serve does not watch, and every other
// action, change nothing and read nothing more.
func (a *Adapter) pullRequest(ctx context.Context, d Delivery) error {
	var ev struct {
		Action  string `json:"action"`
		Number  int    `json:"number"`
		Changes struct {
			Base json.RawMessage `json:"base"`
		} `json:"changes"`
		Repository ghWatchRepo `json:"repository"`
	}
	if err := json.Unmarshal(d.Body, &ev); err != nil {
		return Permanent(errors.New("the pull_request event is not JSON GitHub sends"))
	}
	read := false
	switch ev.Action {
	case "opened", "reopened", "synchronize", "closed", "ready_for_review", "converted_to_draft":
		read = true
	case "edited":
		read = len(ev.Changes.Base) > 0 && string(ev.Changes.Base) != "null"
	}
	t, ok := watchRepoOf(d, ev.Repository)
	if !ok || ev.Number <= 0 {
		return nil
	}
	var seen error
	switch ev.Action {
	case "opened", "edited", "reopened", "synchronize":
		added, err := a.seePull(ctx, t, ev.Number)
		seen = err
		read = read || added
	}
	return firstToRetry(seen, a.watchPullRead(ctx, t, ev.Number, read))
}

// watchPullRead reads the pull request number of the repository t again and applies
// what it read, see [Adapter.recheckPull], when read and serve watches it.
func (a *Adapter) watchPullRead(ctx context.Context, t watchRepo, number int, read bool) error {
	if a.events == nil || !read {
		return nil
	}
	if _, _, watched, err := watchedSubject(a.Store, t.ref, number); err != nil || !watched {
		return err
	}
	reads, err := a.recheckPull(ctx, t, number)
	if err != nil {
		return a.watchFailed(t, err)
	}
	return a.applyRead(ctx, t, reads)
}

// firstToRetry is the error of a delivery whose two parts failed with seen and watch:
// one that a try again may change before a [Permanent] one, so the delivery is handled
// again while either may still pass.
func firstToRetry(seen, watch error) error {
	switch {
	case seen == nil:
		return watch
	case watch == nil || IsPermanent(watch):
		return seen
	}
	return watch
}

// recheckPull reads the pull request number of the repository t, which serve watches,
// and returns what it read: the pull request; when it is open, the tip of its base
// branch, the checks of the tip and of the pull request's head, and how far the head is
// behind the tip. A tip other than the one the record has means the base moved: each
// other open pull request into that base is read too, see [Adapter.readOthers]. A pull request the record no longer has reads nothing. It
// sends every request before any change of the record, and the reads have the time
// before the first, see [watchReads.At].
func (a *Adapter) recheckPull(ctx context.Context, t watchRepo, number int) (watchReads, error) {
	rec, err := loadWatched(a.Store, collectionKey(t.ref))
	if err != nil || rec.Drafts[number] == nil {
		return watchReads{}, err
	}
	at := a.clock()
	w, err := a.watchOf(ctx, t)
	if err != nil {
		return watchReads{}, err
	}
	p, err := w.Pull(ctx, number)
	if err != nil {
		return watchReads{}, err
	}
	reads := watchReads{Pulls: map[int]pullReads{number: {Pull: &p}}, At: at}
	if p.State != "open" {
		return reads, nil
	}
	_, waitBases, err := waitingOf(a.Store, t.ref)
	if err != nil {
		return watchReads{}, err
	}
	base, err := readBase(ctx, w, p.BaseRef, "", rec.baseChecked(p.BaseRef, waitBases[p.BaseRef]) || rec.Drafts[number].byRun())
	if err != nil {
		return watchReads{}, err
	}
	reads.Bases = map[string]baseReads{p.BaseRef: base}
	r, err := readHead(ctx, w, p, base.Tip)
	if err != nil {
		return watchReads{}, err
	}
	reads.Pulls[number] = r
	moved := rec.Bases[p.BaseRef] == nil || rec.Bases[p.BaseRef].Tip != base.Tip
	return reads, readOthers(ctx, w, rec, reads, p.BaseRef, base.Tip, moved)
}

// readBase reads the base branch name: its tip, unless tip is given, and the checks of
// the tip when checks, see [watched.baseChecked].
func readBase(ctx context.Context, w github.Watch, name, tip string, checks bool) (baseReads, error) {
	if tip == "" {
		var err error
		if tip, err = w.BranchTip(ctx, name); err != nil {
			return baseReads{}, err
		}
	}
	if !checks {
		return baseReads{Tip: tip}, nil
	}
	read, err := w.Checks(ctx, tip)
	if err != nil {
		return baseReads{}, err
	}
	return baseReads{Tip: tip, Checks: &read}, nil
}

// readHead is the reads of the open pull request p: p, how far its head is behind tip,
// its base branch's tip, and the checks of its head.
func readHead(ctx context.Context, w github.Watch, p github.PullRead, tip string) (pullReads, error) {
	behind, err := w.Behind(ctx, tip, p.HeadSHA)
	if err != nil {
		return pullReads{}, err
	}
	checks, err := w.Checks(ctx, p.HeadSHA)
	if err != nil {
		return pullReads{}, err
	}
	return pullReads{Pull: &p, Behind: &behind, Checks: &checks}, nil
}

// readOthers adds to reads each open pull request of the record rec into the base branch
// name that reads has not, as [outbox.applyWatch] wants of a caller that read a base.
// When moved, the base's tip is tip, new to the record, so each that a change_request
// entry opened is read, the pull request, and how far its head is behind tip while it
// is open and still goes into name; else, and for a person's pull request, each is
// added with nothing read, which moves only what the base's reads move. A person's pull
// request is read again on the webhooks about it and by the periodic check, so a push
// to a busy base reads none of them.
func readOthers(ctx context.Context, w github.Watch, rec *watched, reads watchReads, name, tip string, moved bool) error {
	for _, n := range sortedKeys(rec.Drafts) {
		d := rec.Drafts[n]
		if _, ok := reads.Pulls[n]; ok || !d.ClosedAt.IsZero() || d.BaseBranch != name {
			continue
		}
		if !moved || !d.byRun() {
			reads.Pulls[n] = pullReads{}
			continue
		}
		p, err := w.Pull(ctx, n)
		if err != nil {
			return err
		}
		r := pullReads{Pull: &p}
		if p.State == "open" && p.BaseRef == name {
			behind, err := w.Behind(ctx, tip, p.HeadSHA)
			if err != nil {
				return err
			}
			r.Behind = &behind
		}
		reads.Pulls[n] = r
	}
	return nil
}

// applyRead applies what serve read about the repository t, see [outbox.applyWatch],
// reads again soon each open pull request whose mergeable GitHub had not computed, see
// [Adapter.recheckSoon], and brings the comment with the verification of each pull request
// read up to date, see [Adapter.keepVerification].
func (a *Adapter) applyRead(ctx context.Context, t watchRepo, reads watchReads) error {
	return a.applyReadOf(ctx, t, reads, 0)
}

// applyReadOf is [Adapter.applyRead] for the run of reads of the pull request own, 0 for
// none: that run goes on as it is, and another pull request whose mergeable GitHub had
// not computed is read again soon, but for a person's pull request read by the
// periodic check, which the next check reads again, so a first check of many pull
// requests starts no run of reads for each.
func (a *Adapter) applyReadOf(ctx context.Context, t watchRepo, reads watchReads, own int) error {
	if err := a.events.applyWatch(t.ref, reads); err != nil {
		return err
	}
	rec, err := loadWatched(a.Store, collectionKey(t.ref))
	if err != nil {
		return err
	}
	var failed error
	for _, n := range sortedKeys(reads.Pulls) {
		d := rec.Drafts[n]
		if d != nil && d.verificationBehind() {
			if _, err := a.keepVerification(ctx, t, n, nil); err != nil {
				failed = firstToRetry(failed, a.verificationFailed(t, n, err))
			}
		}
		if reads.Sweep && (d == nil || !d.byRun()) {
			continue
		}
		if n != own && mergeableUnknown(reads.Pulls[n]) {
			a.recheckSoon(t, n)
		}
	}
	return failed
}

// mergeableUnknown is whether r read an open pull request whose mergeable GitHub had not
// computed.
func mergeableUnknown(r pullReads) bool {
	return r.Pull != nil && r.Pull.State == "open" && r.Pull.Mergeable == nil
}

// recheckSoon reads the pull request number of the repository t again, as
// [Adapter.recheckPull] reads it, at each of [recheckAt] after now, then every
// [recheckEvery], and applies what it read, until a read finds mergeable computed, the
// pull request closed or no longer watched, or a newer read applied, see
// [watchReads.At]. A newer read whose mergeable is not computed starts the run again,
// in place of the one under way: one pull request has one run at a time. It runs beside
// the worker, so no lane waits for it, and none starts once [Adapter.stopRechecks] has
// run. The runs are in memory alone: a restart loses them, and the periodic check reads
// the pull request again. A failed read is logged, and the next one is made at its time,
// unless a retry does not change it, see [Adapter.watchFailed].
func (a *Adapter) recheckSoon(t watchRepo, number int) {
	a.startRecheck(t, number, false)
}

// readSoon reads the pull request number of the repository t at once, beside the
// caller, and applies what it read, as [Adapter.recheckSoon] does, which goes on while
// its mergeable is not computed.
func (a *Adapter) readSoon(t watchRepo, number int) {
	a.startRecheck(t, number, true)
}

// startRecheck starts the run of [Adapter.recheckSoon], with a read at once first when
// now.
func (a *Adapter) startRecheck(t watchRepo, number int, now bool) {
	r := &a.rechecks
	key := t.ref + "#" + strconv.Itoa(number)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	if r.running == nil {
		r.running = map[string]*recheckRun{}
		r.ctx, r.stop = context.WithCancel(context.Background())
	}
	if old := r.running[key]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(r.ctx)
	run := &recheckRun{cancel: cancel}
	r.running[key] = run
	at, every := recheckAt, recheckEvery
	if r.at != nil {
		at = r.at
	}
	if r.every != 0 {
		every = r.every
	}
	if now {
		at = append([]time.Duration{0}, at...)
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			if r.running[key] == run {
				delete(r.running, key)
			}
			r.mu.Unlock()
			cancel()
		}()
		start := time.Now()
		for i := 0; ; i++ {
			after := every * time.Duration(i-len(at)+1)
			if i < len(at) {
				after = at[i]
			} else if len(at) > 0 {
				after += at[len(at)-1]
			}
			timer := time.NewTimer(time.Until(start.Add(after)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			reads, err := a.recheckPull(ctx, t, number)
			if err == nil {
				err = a.applyReadOf(ctx, t, reads, number)
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				err = a.watchFailed(t, err)
				a.log().Warn("reading a pull request serve watches failed; serve reads it again later", slog.String("collection", t.ref), slog.Int("number", number), slog.String("error", err.Error()))
				if IsPermanent(err) {
					return
				}
				continue
			}
			if !mergeableUnknown(reads.Pulls[number]) || a.readAfter(t.ref, number, reads.At) {
				return
			}
		}
	}()
}

// readAfter is whether a read of the pull request number of the collection ref that
// began after at was applied, or the record no longer has the pull request: that read
// decides whether it is read again.
func (a *Adapter) readAfter(ref string, number int, at time.Time) bool {
	rec, err := loadWatched(a.Store, collectionKey(ref))
	if err != nil {
		return false
	}
	d := rec.Drafts[number]
	return d == nil || d.ReadAt.After(at)
}

// stopRechecks stops the runs of [Adapter.recheckSoon], starts none after, and waits
// for those that run to return.
func (a *Adapter) stopRechecks() {
	r := &a.rechecks
	r.mu.Lock()
	r.stopped = true
	if r.stop != nil {
		r.stop()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// pushWatched handles a push to a branch that is the base of open pull requests serve
// watches, or whose change.base_failed is watched: it reads the checks of the branch's
// tip, and how far the head of each of those pull requests is behind that tip when the
// tip is new to the record, see [Adapter.readOthers], and applies what it read. The tip
// is the commit pushed, after, when the record has no tip for the branch or has the
// push's before; else it is read, so a push delivered late, as after retries, does not
// take the tip back. A push that deletes its ref, of a tag, or of another branch, reads
// nothing.
//
// shortcut: before is compared with the record read before the requests, so a read of
// a newer tip that began earlier and is applied meanwhile can still be followed by an
// older after; compare it under the repository's lock if that shows.
func (a *Adapter) pushWatched(ctx context.Context, d Delivery) error {
	var ev struct {
		Ref        string      `json:"ref"`
		Before     string      `json:"before"`
		After      string      `json:"after"`
		Deleted    bool        `json:"deleted"`
		Repository ghWatchRepo `json:"repository"`
	}
	if err := json.Unmarshal(d.Body, &ev); err != nil {
		return Permanent(errors.New("the push event is not JSON GitHub sends"))
	}
	branch, isBranch := strings.CutPrefix(ev.Ref, "refs/heads/")
	t, ok := watchRepoOf(d, ev.Repository)
	if a.events == nil || !ok || ev.Deleted || !isBranch || branch == "" || !github.CommitID(ev.After) {
		return nil
	}
	rec, err := loadWatched(a.Store, collectionKey(t.ref))
	if err != nil {
		return err
	}
	based := rec.Bases[branch] != nil
	for _, dr := range rec.Drafts {
		based = based || dr.ClosedAt.IsZero() && dr.BaseBranch == branch
	}
	if !based {
		return nil
	}
	at := a.clock()
	w, err := a.watchOf(ctx, t)
	if err != nil {
		return a.watchFailed(t, err)
	}
	tip := ev.After
	if b := rec.Bases[branch]; b != nil && b.Tip != "" && b.Tip != ev.Before {
		tip = ""
	}
	_, waitBases, err := waitingOf(a.Store, t.ref)
	if err != nil {
		return err
	}
	base, err := readBase(ctx, w, branch, tip, rec.baseChecked(branch, waitBases[branch]))
	if err != nil {
		return a.watchFailed(t, err)
	}
	reads := watchReads{Pulls: map[int]pullReads{}, Bases: map[string]baseReads{branch: base}, At: at}
	moved := rec.Bases[branch] == nil || rec.Bases[branch].Tip != base.Tip
	if err := readOthers(ctx, w, rec, reads, branch, base.Tip, moved); err != nil {
		return a.watchFailed(t, err)
	}
	return a.applyRead(ctx, t, reads)
}

// ghCommitEvent is what serve reads of a check_suite, a check_run or a status event:
// the commit is check_suite.head_sha, check_run.head_sha or sha, and its branches are
// check_suite.head_branch, check_run.check_suite.head_branch, or each of branches,
// which GitHub lists as up to 10 branches that contain the commit, at their head or not.
type ghCommitEvent struct {
	Action     string `json:"action"`
	SHA        string `json:"sha"`
	CheckSuite struct {
		HeadSHA    string `json:"head_sha"`
		HeadBranch string `json:"head_branch"`
	} `json:"check_suite"`
	CheckRun struct {
		HeadSHA    string `json:"head_sha"`
		CheckSuite struct {
			HeadBranch string `json:"head_branch"`
		} `json:"check_suite"`
	} `json:"check_run"`
	Branches []struct {
		Name string `json:"name"`
	} `json:"branches"`
	Repository ghWatchRepo `json:"repository"`
}

// branches is the names of the branches of the event's commit, as the event has them.
func (ev ghCommitEvent) branches(event string) []string {
	switch event {
	case "check_suite":
		return []string{ev.CheckSuite.HeadBranch}
	case "check_run":
		return []string{ev.CheckRun.CheckSuite.HeadBranch}
	}
	var out []string
	for _, b := range ev.Branches {
		out = append(out, b.Name)
	}
	return out
}

// commit is the commit the event is about, or "" for a check_suite event other than
// completed and a check_run event other than created: a suite that completed changes
// the outcome, and a run created starts a check. A check run that completes completes
// its suite once it is the suite's last.
func (ev ghCommitEvent) commit(event string) string {
	switch {
	case event == "status":
		return ev.SHA
	case event == "check_run" && ev.Action == "created":
		return ev.CheckRun.HeadSHA
	case event == "check_suite" && ev.Action == "completed":
		return ev.CheckSuite.HeadSHA
	}
	return ""
}

// wanted is whether the receiver keeps a delivery of event with body, see
// [Receiver.Wanted]: a check_suite event other than completed is not, nor a check_run
// event other than created, nor one of them or a status event about a commit that is neither the head of a pull request
// serve watches nor the tip of its base branch, see [watchedSha], in a repository where
// no open pull request is watched, see [watchedOpen], since GitHub sends them for each
// commit of every repository. A repository with an open pull request watched keeps
// them, so the checks of a new head that arrive before its pull_request event are
// read, see [Adapter.commitChecks]. It reads memory alone.
func (a *Adapter) wanted(event string, body []byte) bool {
	if event != "check_suite" && event != "check_run" && event != "status" {
		return true
	}
	var ev ghCommitEvent
	if json.Unmarshal(body, &ev) != nil {
		return true
	}
	ref, sha := github.CollectionRef(ev.Repository.ID), ev.commit(event)
	return ref != "" && sha != "" && (watchedSha(a.Store, ref, sha) || watchedOpen(a.Store, ref))
}

// commitChecks handles the check_suite event's completed, the check_run event's created
// and the status event about a commit that is the head of an open pull request serve
// watches or the tip of one of their base branches: for each such base whose checks
// serve reads, see [watched.baseChecked], except for a check_run, whose check has not
// ended, it reads the commit's checks, and adds each
// open pull request into that base with nothing read, see [Adapter.readOthers]; for
// each such pull request, it reads the pull request and the checks of its head as read,
// which is the commit unless the head moved meanwhile. A commit that is neither, on the
// head branch of an open pull request serve watches, not in a fork, is taken as that
// pull request's
// new head, which serve has not read yet, and the pull request is read the same way;
// any other commit reads nothing. Then it applies what it read. A check_run reads
// nothing for a pull request whose change.checks_running is open or waits for the
// commit already, unless its change.checks_passed is too, which the read clears: GitHub
// sends one for each check run, as for each job of a workflow. So that a read that began
// before the check run does not end change.checks_running, the record first keeps when
// the check run came, see [watchedDraft.ChecksFrom].
func (a *Adapter) commitChecks(ctx context.Context, d Delivery) error {
	var ev ghCommitEvent
	if err := json.Unmarshal(d.Body, &ev); err != nil {
		return Permanent(errors.New("the " + d.Event + " event is not JSON GitHub sends"))
	}
	sha := ev.commit(d.Event)
	t, ok := watchRepoOf(d, ev.Repository)
	if a.events == nil || !ok || !github.CommitID(sha) {
		return nil
	}
	rec, err := loadWatched(a.Store, collectionKey(t.ref))
	if err != nil {
		return err
	}
	isHead := func(dr *watchedDraft) bool { return dr.ClosedAt.IsZero() && dr.HeadSHA == sha }
	started := false
	for _, dr := range rec.Drafts {
		started = started || d.Event == "check_run" && isHead(dr)
	}
	if started {
		now := a.clock()
		if err := updateWatched(a.Store, t.ref, now, func(w *watched) error {
			for _, dr := range w.Drafts {
				if isHead(dr) {
					dr.ChecksFrom = now
				}
			}
			return nil
		}); err != nil {
			return err
		}
		// A read applied meanwhile may have opened change.checks_passed.
		if rec, err = loadWatched(a.Store, collectionKey(t.ref)); err != nil {
			return err
		}
	}
	pulls, waitBases, err := waitingOf(a.Store, t.ref)
	if err != nil {
		return err
	}
	var heads []int
	running := false
	for _, n := range sortedKeys(rec.Drafts) {
		dr := rec.Drafts[n]
		openAt := func(kind string) bool { return slices.Contains(opens(dr.Open[kind], pulls[n][kind]), sha) }
		switch {
		case !isHead(dr):
		case d.Event == "check_run" && openAt(contracts.EventChangeChecksRunning) && !openAt(contracts.EventChangeChecksPassed):
			running = true
		default:
			heads = append(heads, n)
		}
	}
	var bases []string
	for _, name := range sortedKeys(rec.Bases) {
		if d.Event != "check_run" && rec.Bases[name].Tip == sha && rec.baseChecked(name, waitBases[name]) {
			bases = append(bases, name)
		}
	}
	if len(heads) == 0 && len(bases) == 0 && !running {
		branches := ev.branches(d.Event)
		for _, n := range sortedKeys(rec.Drafts) {
			if dr := rec.Drafts[n]; dr.ClosedAt.IsZero() && dr.HeadBranch != "" && slices.Contains(branches, dr.HeadBranch) {
				heads = append(heads, n)
			}
		}
	}
	if len(heads) == 0 && len(bases) == 0 {
		return nil
	}
	at := a.clock()
	w, err := a.watchOf(ctx, t)
	if err != nil {
		return a.watchFailed(t, err)
	}
	reads := watchReads{Pulls: map[int]pullReads{}, Bases: map[string]baseReads{}, At: at}
	var checks *github.ChecksRead
	checksOf := func(c string) (*github.ChecksRead, error) {
		if c == sha && checks != nil {
			return checks, nil
		}
		got, err := w.Checks(ctx, c)
		if err != nil {
			return nil, err
		}
		if c == sha {
			checks = &got
		}
		return &got, nil
	}
	for _, n := range heads {
		p, err := w.Pull(ctx, n)
		if err != nil {
			return a.watchFailed(t, err)
		}
		r := pullReads{Pull: &p}
		if p.State == "open" {
			if r.Checks, err = checksOf(p.HeadSHA); err != nil {
				return a.watchFailed(t, err)
			}
		}
		reads.Pulls[n] = r
	}
	for _, name := range bases {
		c, err := checksOf(sha)
		if err != nil {
			return a.watchFailed(t, err)
		}
		// The record's tip may move while the checks are read: they apply to sha alone.
		reads.Bases[name] = baseReads{Checks: c, IfTip: sha}
		if err := readOthers(ctx, w, rec, reads, name, sha, false); err != nil {
			return a.watchFailed(t, err)
		}
	}
	return a.applyRead(ctx, t, reads)
}

// ghWatchComment is a comment or a review as a webhook's payload has it.
type ghWatchComment struct {
	NodeID string `json:"node_id"`
	User   *struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	Body        *string `json:"body"`
	HTMLURL     string  `json:"html_url"`
	CreatedAt   string  `json:"created_at"`
	SubmittedAt string  `json:"submitted_at"`
	State       string  `json:"state"`
}

// read is c as [github.Watch.Comments] reads it, of kind, made or submitted at at.
func (c ghWatchComment) read(kind, at string) github.CommentRead {
	r := github.CommentRead{Kind: kind, NodeID: c.NodeID, Author: "ghost", URL: c.HTMLURL}
	if c.User != nil && c.User.Login != "" {
		r.Author, r.Bot = c.User.Login, c.User.Type == "Bot"
	}
	if c.Body != nil {
		r.Body = *c.Body
	}
	if t, err := time.Parse(time.RFC3339, at); err == nil {
		r.At = t.UTC()
	}
	if kind == github.CommentReview {
		r.ReviewState = strings.ToLower(c.State)
	}
	return r
}

// pullComment queues the change.review_commented event of the comment c on the pull
// request number of the repository t, built from the delivery alone, see
// [commentEvents], when serve watches the pull request, whether a change_request entry
// or a person opened it; it reads nothing on GitHub.
func (a *Adapter) pullComment(d Delivery, repo ghWatchRepo, number int, c github.CommentRead) error {
	t, ok := watchRepoOf(d, repo)
	if a.events == nil || !ok || number <= 0 {
		return nil
	}
	if _, _, watched, err := watchedSubject(a.Store, t.ref, number); err != nil || !watched {
		return err
	}
	return a.events.applyWatch(t.ref, watchReads{Pulls: map[int]pullReads{number: {Comments: []github.CommentRead{c}}}})
}

// pullRequestReview handles the pull_request_review event's submitted, see
// [Adapter.pullComment]; edited and dismissed send nothing.
func (a *Adapter) pullRequestReview(_ context.Context, d Delivery) error {
	var ev struct {
		Action      string         `json:"action"`
		Review      ghWatchComment `json:"review"`
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		Repository ghWatchRepo `json:"repository"`
	}
	if err := json.Unmarshal(d.Body, &ev); err != nil {
		return Permanent(errors.New("the pull_request_review event is not JSON GitHub sends"))
	}
	if ev.Action != "submitted" {
		return nil
	}
	return a.pullComment(d, ev.Repository, ev.PullRequest.Number, ev.Review.read(github.CommentReview, ev.Review.SubmittedAt))
}

// pullRequestReviewComment handles the pull_request_review_comment event's created,
// see [Adapter.pullComment]; edited and deleted send nothing.
func (a *Adapter) pullRequestReviewComment(_ context.Context, d Delivery) error {
	var ev struct {
		Action      string         `json:"action"`
		Comment     ghWatchComment `json:"comment"`
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		Repository ghWatchRepo `json:"repository"`
	}
	if err := json.Unmarshal(d.Body, &ev); err != nil {
		return Permanent(errors.New("the pull_request_review_comment event is not JSON GitHub sends"))
	}
	if ev.Action != "created" {
		return nil
	}
	return a.pullComment(d, ev.Repository, ev.PullRequest.Number, ev.Comment.read(github.CommentOnLine, ev.Comment.CreatedAt))
}

// issueCommentOnPull handles the issue_comment event of a comment on a pull request:
// created, see [Adapter.pullComment]; edited and deleted send nothing. ok is false
// for a comment on an issue, which it leaves to [Adapter.issueComment].
func (a *Adapter) issueCommentOnPull(d Delivery) (ok bool, err error) {
	var ev struct {
		Action string `json:"action"`
		Issue  struct {
			Number      int             `json:"number"`
			PullRequest json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		Comment    ghWatchComment `json:"comment"`
		Repository ghWatchRepo    `json:"repository"`
	}
	if json.Unmarshal(d.Body, &ev) != nil || len(ev.Issue.PullRequest) == 0 || string(ev.Issue.PullRequest) == "null" {
		return false, nil
	}
	if ev.Action != "created" {
		return true, nil
	}
	return true, a.pullComment(d, ev.Repository, ev.Issue.Number, ev.Comment.read(github.CommentOnIssue, ev.Comment.CreatedAt))
}
