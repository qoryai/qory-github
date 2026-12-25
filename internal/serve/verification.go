package serve

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
)

// newerThan is whether the pull request has commits that v did not check: its head
// commit, once known, is not the one v checked.
func (d *watchedDraft) newerThan(v *contracts.ChangeVerification) bool {
	return d.HeadSHA != "" && d.HeadSHA != v.Version
}

// verificationBehind is whether the comment with the verification does not say of newer
// commits what the head commit makes true.
func (d *watchedDraft) verificationBehind() bool {
	return d.Verification != nil && d.newerThan(d.Verification) != d.VerificationNewer
}

// keepVerification brings the comment with the verification on the pull request number of
// the repository t up to date, see [github.Client.KeepVerification], and returns whether
// it changed the comment. sent is the verification of a change_request entry, whose comment
// it posts when there is none; with nil it only edits a comment, to add or remove the line
// about newer commits, and sends no request while that line is right.
//
// The feed, the webhooks and the periodic check call it once they have saved the head
// commit they read. The pull request's turn makes them write one at a time, each from the
// record as it is then. After a write it compares the record again, since a head saved
// during the write may have been compared with the verification before this one.
func (a *Adapter) keepVerification(ctx context.Context, t watchRepo, number int, sent *contracts.ChangeVerification) (bool, error) {
	done, err := a.waitTurn(ctx, t.ref+"#"+strconv.Itoa(number))
	if err != nil {
		return false, err
	}
	defer done()
	changed := false
	for {
		rec, err := loadWatched(a.Store, collectionKey(t.ref))
		if err != nil {
			return changed, err
		}
		d := rec.Drafts[number]
		if d == nil || sent == nil && !d.verificationBehind() {
			return changed, nil
		}
		v := sent
		if v == nil {
			v = d.Verification
		}
		newer := d.newerThan(v)
		tok, err := a.pullToken(ctx, t.installation, t.repo)
		if err != nil {
			return changed, github.Scrubbed(err)
		}
		wrote, err := a.GitHub.KeepVerification(ctx, a.pacer(t.installation), tok, a.slug(), t.id, number, *v, newer, sent != nil)
		if err := a.forgetOn401(t.installation, err); err != nil {
			return changed, err
		}
		changed, sent = changed || wrote, nil
		err = updateWatched(a.Store, t.ref, a.clock(), func(w *watched) error {
			if d := w.Drafts[number]; d != nil {
				d.Verification, d.VerificationNewer = v, newer
			}
			return nil
		})
		if err != nil {
			return changed, err
		}
	}
}

// verificationFailed is the error err of [Adapter.keepVerification] for a delivery, see
// [Adapter.watchFailed]; a [*github.SubmitRefused], which a retry does not change, is
// [Permanent] too. The next periodic check tries again.
func (a *Adapter) verificationFailed(t watchRepo, number int, err error) error {
	var refused *github.SubmitRefused
	err = fmt.Errorf("%w (pull request %d)", err, number)
	if errors.As(err, &refused) {
		return Permanent(err)
	}
	return a.watchFailed(t, err)
}
