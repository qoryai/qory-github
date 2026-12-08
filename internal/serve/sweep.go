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

// sweep is the periodic check of the pull requests serve watches, once a round: for
// each collection of the installation's round, targets, see [puller.sweepCollection].
// A collection whose check fails is logged, and the next one is checked; a suspended or
// deleted installation stops the check. It reads nothing when serve sends no work item
// events.
func (p *puller) sweep(ctx context.Context, installation int64, targets []pullTarget) {
	if p.adapter.events == nil {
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

// sweepCollection checks the pull requests serve watches in the repository of the
// collection ref, while the collection is linked, and applies what it read, see
// [Adapter.applyRead]. It reads, with listings' requests, see [github.Watch]:
//   - each pull request the record has, and each closed one for [closedRead] after it
//     closed, while a condition of it is held, see [heldDraft], or while its end event
//     is pending, see [watchedDraft.endPending], so a pull request reopened with no
//     webhook is seen: one read closed or merged clears each condition still open,
//     sends change.accepted or change.closed until Qory Apiary takes it, and nothing
//     more of it is read;
//   - each base branch the record has and each base of a pull request read open: its
//     tip and the checks of its tip, so a base with no open pull request is watched
//     until its change.base_failed clears;
//   - for each pull request read open: how far its head is behind its base's tip, the
//     checks of its head, and its comments and reviews from [commentsOverlap] before
//     comments_since.
//
// A failed read of a pull request, or of the base it goes into, is logged and leaves
// that pull request as it is this round; the others go on. The reads have the time
// before the first request, see [watchReads.At], so one that began before a webhook's
// read applied is not applied.
func (p *puller) sweepCollection(ctx context.Context, installation int64, ref string) error {
	a := p.adapter
	if ok, err := collectionLinked(p.store, ref); err != nil || !ok {
		return err
	}
	rec, err := loadWatched(p.store, collectionKey(ref))
	if err != nil {
		return err
	}
	pulls, _, err := waitingOf(p.store, ref)
	if err != nil {
		return err
	}
	at := a.clock()
	var numbers []int
	for _, n := range sortedKeys(rec.Drafts) {
		d := rec.Drafts[n]
		if d.ClosedAt.IsZero() || at.Before(d.ClosedAt.Add(closedRead)) || heldDraft(d, pulls[n]) || d.endPending(at) {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) == 0 && len(rec.Bases) == 0 {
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
	reads := watchReads{Pulls: map[int]pullReads{}, Bases: map[string]baseReads{}, At: at, Sweep: true}
	failed := func(what string, err error, attrs ...slog.Attr) {
		if ctx.Err() == nil {
			p.failed(what, a.watchFailed(t, err), append(attrs, slog.String("collection", ref))...)
		}
	}
	open := map[int]github.PullRead{}
	bases := map[string]bool{}
	for name := range rec.Bases {
		bases[name] = true
	}
	for _, n := range numbers {
		pr, err := w.Pull(ctx, n)
		switch {
		case err != nil:
			failed("checking a pull request serve watches", err, slog.Int("number", n))
			reads.Pulls[n] = pullReads{}
		case pr.State != "open":
			reads.Pulls[n] = pullReads{Pull: &pr}
		default:
			open[n] = pr
			bases[pr.BaseRef] = true
		}
	}
	for _, name := range sortedKeys(bases) {
		b, err := readBase(ctx, w, name, "")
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
		r, err := readHead(ctx, w, pr, base.Tip)
		if err == nil {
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
	return a.applyRead(t, reads)
}
