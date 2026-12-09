package serve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
)

// changesSeenSink sends POST /v1/changes-seen: Qory Apiary's client, see
// [Apiary.ChangesSeen].
type changesSeenSink interface {
	ChangesSeen(ctx context.Context, req contracts.ChangesSeen) error
}

// seenNotServedEvery is how often the line that Qory Apiary does not take changes seen
// is logged at most.
const seenNotServedEvery = 24 * time.Hour

// seenSink is the adapter's sink of changes seen, or nil when its sink sends none, as a
// test's: then no pull request is sent or watched from changes seen.
func (a *Adapter) seenSink() changesSeenSink {
	s, _ := a.Sink.(changesSeenSink)
	return s
}

// seenRefused handles an error of changes seen that sending again does not change: a
// 404, as from a Qory Apiary that does not take changes seen yet, logged once a day at
// most, and any other [Permanent] error, logged. It returns false for any other error,
// which the caller returns.
func (a *Adapter) seenRefused(ref string, err error) bool {
	switch {
	case notServed(err):
		a.seenOnce.Do(func() { a.seenLog = &throttle{every: seenNotServedEvery} })
		if ok, _ := a.seenLog.allow(); ok {
			a.log().Warn("Qory Apiary does not take changes seen yet, so serve sends it no pull request; the periodic check sends them once Qory Apiary is upgraded")
		}
		return true
	case IsPermanent(err):
		a.log().Error("Qory Apiary refused the changes seen", slog.String("collection", ref), slog.String("error", err.Error()))
		return true
	}
	return false
}

// seenAgain is whether req, a change of the collection ref, is the body sent last for
// that change: two webhooks read in one second with the same data make one body, and
// Qory Apiary refuses a body sent twice as a replay. It keeps req's body for its change
// and forgets those of an earlier second; [Adapter.seenForget] forgets a body Qory
// Apiary did not take.
func (a *Adapter) seenAgain(ref string, req contracts.ChangesSeen) bool {
	body, err := json.Marshal(req)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(body)
	key := ref + " " + req.Changes[0].Ref
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if last, ok := a.seenLast[key]; ok && last.time == req.Time && last.sum == sum {
		return true
	}
	for k, last := range a.seenLast {
		if last.time != req.Time {
			delete(a.seenLast, k)
		}
	}
	if a.seenLast == nil {
		a.seenLast = map[string]seenBody{}
	}
	a.seenLast[key] = seenBody{time: req.Time, sum: sum}
	return false
}

// seenForget forgets req, a change of the collection ref that Qory Apiary did not take,
// so the same body may be sent again, see [Adapter.seenAgain].
func (a *Adapter) seenForget(ref string, req contracts.ChangesSeen) {
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if last, ok := a.seenLast[ref+" "+req.Changes[0].Ref]; ok && last.time == req.Time {
		delete(a.seenLast, ref+" "+req.Changes[0].Ref)
	}
}

// seenBody is a body of changes seen sent: its time and its hash.
type seenBody struct {
	time string
	sum  [sha256.Size]byte
}

// seePull sends Qory Apiary the pull request number of the repository t in changes
// seen, as an event of one change, when the collection is linked: it reads the pull
// request, see [github.Watch.SeenPull], with the time before the read, and sends it
// while it is open, unless it is the body sent last, see [Adapter.seenAgain]. Once
// Qory Apiary takes it, a person's pull request serve does not watch is watched from
// then on, see [watchSeen], and added says so. A pull request GitHub no longer has, one
// that is closed, and one Qory Apiary would refuse, logged by its number, send nothing.
//
// Qory Apiary's 429 is waited out for its Retry-After, and the pull request is read and
// sent again, [rateLimitedTries] sends in all: the contract builds a retry anew, with a
// later time, and a read again gives that time. An error that a try again may change is
// returned, so the delivery is handled again and reads the pull request again.
func (a *Adapter) seePull(ctx context.Context, t watchRepo, number int) (added bool, err error) {
	sink := a.seenSink()
	if sink == nil {
		return false, nil
	}
	if ok, err := collectionLinked(a.Store, t.ref); err != nil || !ok {
		return false, err
	}
	w, err := a.watchOf(ctx, t)
	if err != nil {
		return false, a.watchFailed(t, err)
	}
	for try := 1; ; try++ {
		p, err := w.SeenPull(ctx, t.id, number, a.slug())
		switch {
		case github.Gone(err):
			return false, nil
		case err != nil:
			return false, a.watchFailed(t, err)
		case p.Pull.State != "open":
			return false, nil
		case p.Skip != "":
			a.log().Info("the pull request is not sent in changes seen", slog.String("collection", t.ref), slog.Int("number", number), slog.String("why", p.Skip))
			return false, nil
		}
		req := contracts.ChangesSeen{Version: contracts.Version, Time: contracts.FormatTime(p.At), CollectionRef: t.ref, Changes: []contracts.SeenChange{p.Change}}
		if a.seenAgain(t.ref, req) {
			return false, nil
		}
		if err := sink.ChangesSeen(ctx, req); err != nil {
			a.seenForget(t.ref, req)
			if wait, ok := retryWait(err); ok && try < rateLimitedTries {
				if err := a.seenWait(ctx, wait); err != nil {
					return false, err
				}
				continue
			}
			if a.seenRefused(t.ref, err) {
				return false, nil
			}
			return false, err
		}
		if a.events == nil {
			return false, nil
		}
		got, err := watchSeen(a.Store, a.clock(), t.ref, t.installation, []github.SeenPull{p})
		return len(got) > 0, err
	}
}

// seenWait waits d before changes seen is sent again, or until ctx is done, with
// seenSleep when set.
func (a *Adapter) seenWait(ctx context.Context, d time.Duration) error {
	if a.seenSleep != nil {
		return a.seenSleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// listSeen sends Qory Apiary the open pull requests of the repository t in changes
// seen, as one listing, see [github.Watch.ListSeen], with w, and watches each person's
// pull request of each part Qory Apiary takes, see [watchSeen]. It returns every open
// pull request read, by number, or nil when the listing did not finish: a listing that
// stops once the collection is no longer linked, or that Qory Apiary refuses, see
// [Adapter.seenRefused], returns nil with no error.
func (a *Adapter) listSeen(ctx context.Context, sink changesSeenSink, t watchRepo, w github.Watch) (map[int]github.PullRead, error) {
	open, err := w.ListSeen(ctx, t.id, a.slug(), func(ctx context.Context, req contracts.ChangesSeen, pulls []github.SeenPull) error {
		if ok, err := collectionLinked(a.Store, t.ref); err != nil || !ok {
			if err != nil {
				return err
			}
			return errNotLinked
		}
		if err := sink.ChangesSeen(ctx, req); err != nil {
			return err
		}
		if a.events == nil {
			return nil
		}
		_, err := watchSeen(a.Store, a.clock(), t.ref, t.installation, pulls)
		return err
	}, func(number int, why string) {
		a.log().Info("the pull request is not sent in changes seen", slog.String("collection", t.ref), slog.Int("number", number), slog.String("why", why))
	})
	switch {
	case err == nil:
		return open, nil
	case errors.Is(err, errNotLinked) || a.seenRefused(t.ref, err):
		return nil, nil
	}
	return nil, err
}
