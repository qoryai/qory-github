package serve

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/qoryai/qory-github"
)

// closedRead is how long after a watched pull request was closed or merged the periodic
// check still reads it, so a pull request reopened with no webhook is seen; past that,
// it reads it only while a condition of it is held, see [heldDraft].
const closedRead = 7 * 24 * time.Hour

// commentsOverlap is how long before comments_since the periodic check reads the
// comments of a watched pull request, so a comment that GitHub lists a little after its
// time is still read; [watchedDraft.Seen] keeps a comment read twice from being sent
// twice.
const commentsOverlap = 5 * time.Minute

// sweep is the periodic check of the pull requests of the installation's round, once a
// round: for each collection of the round, targets, see [puller.sweepCollection]. A
// collection whose check fails is logged, and the next one is checked; a suspended or
// deleted installation stops the check. It reads nothing when serve sends neither
// changes seen nor work item events.
func (p *puller) sweep(ctx context.Context, installation int64, targets []pullTarget) {
	if p.adapter.events == nil && p.adapter.seenSink() == nil {
		return
	}
	for _, t := range targets {
		err := p.sweepCollection(ctx, installation, t.ref)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			p.failed("checking the pull requests serve watches", err, slog.String("collection", t.ref))
			if errors.Is(err, github.ErrSuspended) || errors.Is(err, github.ErrInstallationGone) {
				return
			}
		}
	}
}

// sweepCollection checks the pull requests of the repository of the collection ref,
// while the collection is linked. First it sends Qory Apiary the repository's open
// pull requests in changes seen, as one listing, see [Adapter.listSeen], which watches
// each person's pull request Qory Apiary takes. Then it checks the pull requests serve
// watches and applies what it read, see [Adapter.applyRead]. It reads, with listings'
// requests, see [github.Watch]:
//   - each pull request the record has that is open, or that the listing read open,
//     and each one closed while a condition of it is held, see [heldDraft], or while
//     its end event is pending, see [watchedDraft.endPending]: the listing's read of a
//     person's pull request serves as its read; every other one is read alone. A pull
//     request a change_request entry opened is read for [closedRead]
//     after it closed too, so one reopened with no webhook is seen; a person's is seen
//     in the next listing. One read closed or merged clears each condition still open,
//     sends change.accepted or change.closed until Qory Apiary takes it, and nothing
//     more of it is read;
//   - each base branch the record has and each base of a pull request read open: its
//     tip, and the checks of its tip when [watched.baseChecked], so a base with no
//     open pull request is watched until its change.base_failed clears;
//   - for each pull request read open: how far its head is behind its base's tip and
//     the checks of its head; and for one a change_request entry opened, its comments
//     and reviews from [commentsOverlap] before comments_since.
//
// A person's pull request read at the head and base tip of the compare applied last has
// its checks read alone, with no compare, so how far it is behind stays, see
// [watchedDraft.unmoved]. One whose
// merge conflicts GitHub had not yet worked out is read again at the end, see
// [puller.mergeableAgain].
//
// A failed listing is logged, and each person's open pull request is then read alone. A failed
// read of a pull request, or of the base it goes into, is logged and leaves that pull
// request as it is this round; the others go on. The reads have the time before the
// listing, see [watchReads.At], so one that began before a webhook's read applied is
// not applied.
func (p *puller) sweepCollection(ctx context.Context, installation int64, ref string) error {
	a := p.adapter
	if ok, err := collectionLinked(p.store, ref); err != nil || !ok {
		return err
	}
	sink := a.seenSink()
	rec, err := loadWatched(p.store, collectionKey(ref))
	if err != nil {
		return err
	}
	if sink == nil && (a.events == nil || len(rec.Drafts) == 0 && len(rec.Bases) == 0) {
		return nil
	}
	id, err := repositoryID(ref)
	if err != nil {
		return err
	}
	l := github.Lister{
		Client: a.GitHub,
		Pacer:  a.pacer(installation),
		Token:  func(ctx context.Context) (string, error) { return a.token(ctx, installation, id, "read") },
		Slug:   a.Slug,
	}
	// The repository's owner/name, which the reads of a pull request take, as GitHub has
	// it now, so a repository renamed is still read.
	repo, _, err := l.ReadRepository(ctx, id)
	if err := a.forgetOn401(installation, err); err != nil {
		return err
	}
	t := watchRepo{installation: installation, id: id, ref: ref, repo: repo}
	w, err := a.watchOf(ctx, t)
	if err != nil {
		return a.watchFailed(t, err)
	}
	w.Listing = true
	failed := func(what string, err error, attrs ...slog.Attr) {
		if ctx.Err() == nil {
			p.failed(what, a.watchFailed(t, err), append(attrs, slog.String("collection", ref))...)
		}
	}
	at := a.clock()
	var listed map[int]github.PullRead
	if sink != nil {
		if listed, err = a.listSeen(ctx, sink, t, w); err != nil {
			failed("sending the open pull requests in changes seen", err)
		}
	}
	if a.events == nil {
		return ctx.Err()
	}
	// The listing may have added people's pull requests.
	if rec, err = loadWatched(p.store, collectionKey(ref)); err != nil {
		return err
	}
	pulls, waitBases, err := waitingOf(p.store, ref)
	if err != nil {
		return err
	}
	var numbers []int
	for _, n := range sortedKeys(rec.Drafts) {
		d := rec.Drafts[n]
		_, inListing := listed[n]
		if d.ClosedAt.IsZero() || inListing || d.byRun() && at.Before(d.ClosedAt.Add(closedRead)) || heldDraft(d, pulls[n]) || d.endPending(at) {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) == 0 && len(rec.Bases) == 0 {
		return nil
	}
	reads := watchReads{Pulls: map[int]pullReads{}, Bases: map[string]baseReads{}, At: at, Sweep: true}
	open := map[int]github.PullRead{}
	bases := map[string]bool{}
	for name := range rec.Bases {
		bases[name] = true
	}
	checked := map[string]bool{}
	for _, n := range numbers {
		pr, ok := listed[n]
		if !ok || rec.Drafts[n].byRun() {
			if pr, err = w.Pull(ctx, n); err != nil {
				failed("checking a pull request serve watches", err, slog.Int("number", n))
				reads.Pulls[n] = pullReads{}
				continue
			}
		}
		if pr.State != "open" {
			reads.Pulls[n] = pullReads{Pull: &pr}
			continue
		}
		open[n] = pr
		bases[pr.BaseRef] = true
		checked[pr.BaseRef] = checked[pr.BaseRef] || rec.Drafts[n].byRun()
	}
	for _, name := range sortedKeys(bases) {
		b, err := readBase(ctx, w, name, "", checked[name] || rec.baseChecked(name, waitBases[name]))
		if err != nil {
			failed("checking a base branch of the pull requests serve watches", err, slog.String("branch", name))
			continue
		}
		reads.Bases[name] = b
	}
	for _, n := range sortedKeys(open) {
		pr := open[n]
		reads.Pulls[n] = pullReads{}
		base, ok := reads.Bases[pr.BaseRef]
		if !ok {
			continue
		}
		var r pullReads
		if rec.Drafts[n].unmoved(pr, base.Tip) {
			var checks github.ChecksRead
			checks, err = w.Checks(ctx, pr.HeadSHA)
			r = pullReads{Pull: &pr, Checks: &checks}
		} else {
			r, err = readHead(ctx, w, pr, base.Tip)
		}
		if err == nil && rec.Drafts[n].byRun() {
			var since time.Time
			if s := rec.Drafts[n].CommentsSince; !s.IsZero() {
				since = s.Add(-commentsOverlap)
			}
			r.Comments, err = w.Comments(ctx, n, since)
			r.AllComments = true
		}
		if err != nil {
			failed("checking a pull request serve watches", err, slog.Int("number", n))
			continue
		}
		reads.Pulls[n] = r
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The collection may have been unlinked while it was read.
	if ok, err := collectionLinked(p.store, ref); err != nil || !ok {
		return err
	}
	if err := a.applyRead(t, reads); err != nil {
		return err
	}
	return p.mergeableAgain(ctx, t, w, rec, reads, failed)
}

// mergeableWait is how long the periodic check waits before it reads again a person's
// pull request whose merge conflicts GitHub had not yet worked out, see
// [puller.mergeableAgain].
const mergeableWait = 10 * time.Second

// mergeableAgain reads again, after [mergeableWait], each person's open pull request of
// reads, the periodic check's, whose merge conflicts GitHub had not yet worked out: 1
// read each, which also has GitHub work them out. A pull request read at the same head
// with the result is applied, so change.conflicted follows it at this check; one still
// not worked out, or with a new head, waits for its webhook or the next check. A
// failed read is logged.
func (p *puller) mergeableAgain(ctx context.Context, t watchRepo, w github.Watch, rec *watched, reads watchReads, failed func(string, error, ...slog.Attr)) error {
	var unknown []int
	for _, n := range sortedKeys(reads.Pulls) {
		r := reads.Pulls[n]
		if d := rec.Drafts[n]; d != nil && !d.byRun() && r.Pull != nil && r.Pull.State == "open" && r.Pull.Mergeable == nil {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	if err := p.wait(ctx, mergeableWait); err != nil {
		return err
	}
	again := watchReads{Pulls: map[int]pullReads{}, At: p.adapter.clock()}
	for _, n := range unknown {
		pr, err := w.Pull(ctx, n)
		if err != nil {
			failed("checking a pull request serve watches", err, slog.Int("number", n))
			continue
		}
		if pr.State == "open" && pr.Mergeable != nil && pr.HeadSHA == reads.Pulls[n].Pull.HeadSHA && pr.BaseRef == reads.Pulls[n].Pull.BaseRef {
			again.Pulls[n] = pullReads{Pull: &pr}
		}
	}
	if len(again.Pulls) == 0 {
		return ctx.Err()
	}
	if ok, err := collectionLinked(p.store, t.ref); err != nil || !ok {
		return err
	}
	return p.adapter.applyRead(t, again)
}
