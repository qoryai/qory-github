package serve

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// nsEventsOut is the outbox of work item events: each event that waits to be sent to
// Qory Apiary, by its outbox key, see [eventEntry.outboxKey]. An entry is kept with no
// expiry, so it waits across a restart, until the [eventSender] delivers or drops it.
const nsEventsOut = "events_out"

// The tries of a work item event: after a try that may pass, the next waits
// eventFirstBackoff, doubling to eventMaxBackoff; a try that fails eventRetryFor after
// the event was queued drops it. notServedEvery is how often the line that Qory Apiary
// does not take work item events is logged at most. eventIdle is the longest the sender
// waits with nothing to send before it reads the outbox again.
const (
	eventFirstBackoff = 2 * time.Second
	eventMaxBackoff   = 5 * time.Minute
	eventRetryFor     = 24 * time.Hour
	notServedEvery    = 24 * time.Hour
	eventIdle         = time.Hour
)

// WorkItemEvent sends POST /v1/work-item-events. An event with a collection_ref, the
// event of a base branch, is a request for that collection: when Qory Apiary answers
// 409 collection_not_linked, [Apiary.Unlinked] is called with the ref, as for
// [Apiary.Items], and 409 connection_ended calls [Apiary.Ended] with the collection's
// connection. An event of a pull request names no collection and no connection. The
// error is the answer as [Apiary.judge] reads it, and names the event's kind and key,
// never its summary or its comment; the [eventSender] decides what each answer does.
func (a *Apiary) WorkItemEvent(ctx context.Context, req contracts.WorkItemEvent) error {
	what := "sending the work item event " + req.Kind + " " + req.Key
	if req.CollectionRef == "" {
		return a.post(ctx, what, routeWorkItemEvents, "", "", func(t string) any { req.Time = t; return req })
	}
	began := linkMoment()
	err := a.post(ctx, what, routeWorkItemEvents, req.CollectionRef, "", func(t string) any { req.Time = t; return req })
	return a.unlinkOn(err, req.CollectionRef, began)
}

// eventEntry is one work item event that waits in the outbox, with what serve needs to
// build its request when it sends it. Repository is the repository's collection ref.
// The event of a pull request has Number, the pull request's number, and is sent with
// the newest change_request_id and target of the pull request, or the change_ref of a
// person's pull request, read as it is sent; the
// event of a base branch has Base, the branch's name, and is sent with Repository as
// its collection_ref. Comment is set for the kind change.review_commented alone.
// CommentAt is when the comment was made, for change.review_commented; it is not sent.
// Checks are the failed checks an open change.checks_failed lists, without their logs,
// which are read as the event is sent and never kept. Ended is every check that an open
// change.checks_passed lists.
// Queued is when the event was queued, in Unix nanoseconds, later than that of every
// event queued before it in this process: it orders the outbox, oldest first, and
// tells an entry from the newer event that replaces it.
type eventEntry struct {
	Repository string                  `json:"repository"`
	Number     int                     `json:"number,omitempty"`
	Base       string                  `json:"base,omitempty"`
	Kind       string                  `json:"kind"`
	Key        string                  `json:"key"`
	State      string                  `json:"state"`
	Summary    string                  `json:"summary"`
	Comment    *contracts.EventComment `json:"comment,omitempty"`
	CommentAt  time.Time               `json:"comment_at,omitzero"`
	Checks     []github.FailedCheck    `json:"checks,omitempty"`
	Ended      []contracts.EventCheck  `json:"ended,omitempty"`
	Queued     int64                   `json:"queued"`
}

// outboxKey is where the outbox keeps e: repository#number|kind|key for the event of
// a pull request, and repository|base|kind|key for the event of a base branch. A newer
// event under the same outbox key replaces the one that waits there.
func (e eventEntry) outboxKey() string {
	if e.Number != 0 {
		return e.Repository + "#" + strconv.Itoa(e.Number) + "|" + e.Kind + "|" + e.Key
	}
	return e.Repository + "|" + e.Base + "|" + e.Kind + "|" + e.Key
}

// eventSubject is the subject of a pull request's events: the change_request_id of the
// newest version that serve applied to the pull request, and that entry's target; or,
// for a person's pull request, ChangeRef, its collection and its ref as changes seen
// sent it, such as #34.
type eventSubject struct {
	ChangeRequestID string
	Target          contracts.Target
	ChangeRef       *contracts.EventChangeRef
}

// outbox is the store's outbox of work item events. One outbox serves the process: its
// lock orders each write with the sender's removal, so a removal never drops a newer
// event that replaced the one sent. It is safe for concurrent use.
type outbox struct {
	store *store.Store
	// now is the clock, nil time.Now.
	now func() time.Time
	// slug is the App's slug, whose bot writes the comment with the verification, see
	// [commentEvents].
	slug func() string

	mu   sync.Mutex
	last int64
	// wake has a value when an event was queued since the sender last read the outbox.
	wake chan struct{}
}

func newOutbox(st *store.Store, now func() time.Time, slug func() string) *outbox {
	return &outbox{store: st, now: now, slug: slug, wake: make(chan struct{}, 1)}
}

// clock is the outbox's time now.
func (o *outbox) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// queue puts e in the outbox, in place of the event that waits under its outbox key,
// if any, and wakes the sender. An event equal to the one that waits, but for Queued,
// leaves that one as it is, so its tries and its 24 hours go on. It sends nothing and
// never waits for Qory Apiary.
func (o *outbox) queue(e eventEntry) error {
	if e.Repository == "" || (e.Number == 0) == (e.Base == "") {
		return errors.New("a work item event names a repository, and a pull request's number or a base branch")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if kept, err := o.store.Get(nsEventsOut, e.outboxKey()); err == nil {
		var w eventEntry
		if json.Unmarshal(kept, &w) == nil {
			e.Queued = w.Queued
			if same, err := json.Marshal(e); err == nil && bytes.Equal(same, kept) {
				return nil
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	e.Queued = max(o.clock().UnixNano(), o.last+1)
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := o.store.Put(nsEventsOut, e.outboxKey(), b, 0); err != nil {
		return err
	}
	o.last = e.Queued
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return nil
}

// waiting is every event in the outbox, oldest first, and the outbox keys of the
// entries that cannot be read, which it drops.
func (o *outbox) waiting() ([]eventEntry, []string, error) {
	var out []eventEntry
	var bad []string
	err := o.store.Each(nsEventsOut, func(key string, v []byte) error {
		var e eventEntry
		if json.Unmarshal(v, &e) != nil || e.outboxKey() != key {
			bad = append(bad, key)
			return nil
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for _, key := range bad {
		if err := o.store.Delete(nsEventsOut, key); err != nil {
			return nil, nil, err
		}
	}
	slices.SortFunc(out, func(a, b eventEntry) int { return cmp.Compare(a.Queued, b.Queued) })
	return out, bad, nil
}

// remove drops e from the outbox, unless a newer event replaced it.
func (o *outbox) remove(e eventEntry) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, err := o.store.Get(nsEventsOut, e.outboxKey())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var kept eventEntry
	if json.Unmarshal(b, &kept) == nil && kept.Queued != e.Queued {
		return nil
	}
	return o.store.Delete(nsEventsOut, e.outboxKey())
}

// eventSender sends the outbox's events to Qory Apiary, one at a time, oldest first,
// from one goroutine, see [eventSender.run]. It sends the event that waits under an
// outbox key, so an event a newer one replaced is never sent again, and two events of
// one outbox key have time values at least one second apart. It reads each answer:
//
//   - a signed 2xx: the event is delivered, so delivered is called with it, and then
//     it leaves the outbox;
//   - 409 connection_suspended, or a 409 or a 403 with no code, see [sentAgain]: the
//     event waits and is sent again, with the backoff, for as long as it takes;
//   - a 404, signed or not: Qory Apiary does not take work item events yet, so the
//     event is dropped, and one line says so once a day at most;
//   - a 429: the event is sent again once the Retry-After is over;
//   - another refusal [Permanent] marks, 400, 413, 403 with a code, 409
//     connection_ended or collection_not_linked among them: the event is dropped, and
//     a line names its kind and its key; dropped is told when it was refused, see
//     [watchRefused];
//   - any other, an [Outage] or [Held] among them: the event is sent again with the
//     backoff, see [eventFirstBackoff], and dropped when a try fails 24 hours after it
//     was queued.
//
// No line names an event's summary, its comment or a check's log.
type eventSender struct {
	outbox *outbox
	apiary *Apiary
	// subject, when set, is the subject of the events of the pull request number of the
	// repository, read as each one is sent, and false when serve does not watch the pull
	// request: its events are then dropped. nil watches none.
	subject func(repository string, number int) (eventSubject, bool, error)
	// logs, when set, is the log of each of the failed checks of the repository, read as
	// their event is sent, "" for one that has none or cannot be read. It returns within
	// [checkLogsFor], since the other events wait meanwhile.
	logs func(ctx context.Context, repository string, checks []github.FailedCheck) []string
	// delivered, when set, is called with each event Qory Apiary answered with a signed
	// 2xx, before the event leaves the outbox, and on no other answer.
	delivered func(eventEntry)
	// dropped, when set, is called with each event dropped undelivered, once the event
	// has left the outbox. refused is true after a refusal that sending again does not
	// change: a 400, a 413 or a 403 with a code. It is false after a 404, a 409
	// connection_ended or collection_not_linked, or 24 hours of failed tries.
	dropped func(e eventEntry, refused bool)
	log     *slog.Logger

	once      sync.Once
	notServed *throttle
	// tries are the failed tries of the event that waits under each outbox key, and
	// sentAt is the time, in Unix seconds, of the latest event sent under each, kept
	// until the clock is a second past it. Only run's goroutine reads and writes them.
	tries  map[string]eventTry
	sentAt map[string]int64
}

// eventTry is when the event queued at queued is sent again, and the backoff it waited.
type eventTry struct {
	queued  int64
	next    time.Time
	backoff time.Duration
}

func (s *eventSender) init() {
	s.once.Do(func() {
		s.notServed = &throttle{every: notServedEvery, now: s.apiary.now}
		s.tries, s.sentAt = map[string]eventTry{}, map[string]int64{}
	})
}

// run sends the outbox's events until ctx is done, those that waited across a restart
// first. An event queued meanwhile wakes it.
func (s *eventSender) run(ctx context.Context) {
	for ctx.Err() == nil {
		wait := s.step(ctx)
		if wait <= 0 {
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-s.outbox.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// step sends the oldest event that may be sent now and returns 0, or, when none may,
// returns how long until one may, eventIdle at most. An open event of [checkKinds] waits
// while an older event of these kinds of its pull request is in the outbox.
func (s *eventSender) step(ctx context.Context) time.Duration {
	s.init()
	entries, bad, err := s.outbox.waiting()
	for _, key := range bad {
		s.log.Warn("an entry of the outbox of work item events could not be read, so serve dropped it", slog.String("entry", key))
	}
	if err != nil {
		s.log.Error("reading the outbox of work item events", slog.String("error", err.Error()))
		return eventFirstBackoff
	}
	now := s.apiary.now()
	s.forget(now, entries)
	wait := eventIdle
	// older has each pull request with an event of [checkKinds] that waits.
	older := map[string]bool{}
	for _, e := range entries {
		pull, onChecks := e.Repository+"#"+strconv.Itoa(e.Number), slices.Contains(checkKinds, e.Kind)
		if onChecks && e.State == contracts.EventOpen && older[pull] {
			continue
		}
		at := s.readyAt(e)
		if !at.After(now) {
			s.send(ctx, e)
			return 0
		}
		wait = min(wait, at.Sub(now))
		older[pull] = older[pull] || onChecks
	}
	return wait
}

// readyAt is when e may be sent: a second after the latest event of its outbox key,
// and not before its next try.
func (s *eventSender) readyAt(e eventEntry) time.Time {
	k := e.outboxKey()
	var at time.Time
	if sec, ok := s.sentAt[k]; ok {
		at = time.Unix(sec+1, 0)
	}
	if t, ok := s.tries[k]; ok && t.queued == e.Queued && t.next.After(at) {
		at = t.next
	}
	return at
}

// forget drops the tries of events no longer in the outbox, and each time a second
// old at now.
func (s *eventSender) forget(now time.Time, entries []eventEntry) {
	waiting := map[string]int64{}
	for _, e := range entries {
		waiting[e.outboxKey()] = e.Queued
	}
	for k, t := range s.tries {
		if q, ok := waiting[k]; !ok || q != t.queued {
			delete(s.tries, k)
		}
	}
	for k, sec := range s.sentAt {
		if now.Unix() > sec {
			delete(s.sentAt, k)
		}
	}
}

// send sends e once and acts on the answer, see [eventSender].
func (s *eventSender) send(ctx context.Context, e eventEntry) {
	req := contracts.WorkItemEvent{Version: contracts.Version, Kind: e.Kind, Key: e.Key, State: e.State, Summary: e.Summary, Comment: e.Comment, Checks: e.Ended}
	if e.Number != 0 {
		var sub eventSubject
		ok, err := false, error(nil)
		if s.subject != nil {
			sub, ok, err = s.subject(e.Repository, e.Number)
		}
		if err != nil {
			s.again(e, s.apiary.now(), err, true)
			return
		}
		if !ok {
			s.drop(e)
			s.log.Info("serve no longer watches the pull request of a work item event, so it dropped the event",
				slog.String("repository", e.Repository), slog.Int("number", e.Number), slog.String("kind", e.Kind), slog.String("key", e.Key))
			return
		}
		if sub.ChangeRef != nil {
			req.ChangeRef = sub.ChangeRef
		} else {
			req.ChangeRequestID, req.Target = sub.ChangeRequestID, &sub.Target
		}
	} else {
		req.CollectionRef = e.Repository
	}
	if len(e.Checks) > 0 {
		logs := make([]string, len(e.Checks))
		if s.logs != nil {
			logs = s.logs(ctx, e.Repository, e.Checks)
		}
		for i, c := range e.Checks {
			req.FailedChecks = append(req.FailedChecks, contracts.EventFailedCheck{Name: c.Name, Log: logs[i]})
		}
		fitLogs(&req)
	}
	// shortcut: the client waits out up to rateLimitedTries 429s itself, an hour each
	// at most, without reading the outbox again, so an event that a newer one replaced
	// meanwhile may still be sent, with the subject read before the wait; give the
	// sender the 429 at once if Qory Apiary ever sends long Retry-After values.
	err := s.apiary.WorkItemEvent(ctx, req)
	if err != nil && ctx.Err() != nil {
		// serve stops: the event waits in the outbox for the next start. One that Qory
		// Apiary took leaves the outbox below.
		return
	}
	now := s.apiary.now()
	// The request's time is the clock's second at a try, so the next event of the key
	// waits for a later second than now's. shortcut: sentAt is in memory alone, so an
	// event sent within a second after a restart may carry the time of the one before;
	// keep it in the store if serve ever restarts that fast.
	k := e.outboxKey()
	s.sentAt[k] = now.Unix()
	if wait, ok := retryWait(err); ok {
		t := s.tries[k]
		s.tries[k] = eventTry{queued: e.Queued, next: now.Add(wait), backoff: t.backoff}
		return
	}
	switch {
	case err == nil:
		// The record keeps what Qory Apiary took before the event leaves the outbox, so
		// no transition finds the key neither open nor waiting. A crash between the two
		// sends the event again, and Qory Apiary answers a repeat with 204.
		if s.delivered != nil {
			s.delivered(e)
		}
		s.drop(e)
		delete(s.tries, k)
	case sentAgain(err):
		// Tested first: judge marks a 409 connection_suspended [Permanent].
		s.again(e, now, err, false)
	case notServed(err):
		s.dropUndelivered(e, false)
		if ok, _ := s.notServed.allow(); ok {
			s.log.Warn("Qory Apiary does not take work item events yet; they are sent again when serve next checks the pull requests after Qory Apiary is upgraded to take them")
		}
	case IsPermanent(err):
		s.dropUndelivered(e, !refusedAs(err, http.StatusConflict, ""))
		s.log.Warn("Qory Apiary refused a work item event, so serve dropped it", slog.String("kind", e.Kind), slog.String("key", e.Key), slog.String("error", err.Error()))
	default:
		s.again(e, now, err, true)
	}
}

// fitLogs shortens the logs of req, from their start, so that the request stays under
// [contracts.MaxRequest] as it is sent. The room is shared: a log shorter than its share
// stays whole and leaves the rest to the longer ones.
func fitLogs(req *contracts.WorkItemEvent) {
	size := func(v any) int {
		b, _ := json.Marshal(v)
		return len(b)
	}
	bare := *req
	bare.Time = contracts.FormatTime(time.Time{})
	bare.FailedChecks = slices.Clone(req.FailedChecks)
	byLog := make([]*contracts.EventFailedCheck, len(req.FailedChecks))
	for i := range req.FailedChecks {
		bare.FailedChecks[i].Log = ""
		byLog[i] = &req.FailedChecks[i]
	}
	slices.SortStableFunc(byLog, func(a, b *contracts.EventFailedCheck) int { return cmp.Compare(size(a.Log), size(b.Log)) })
	const member = len(`,"log":`)
	room := contracts.MaxRequest - 1 - size(bare)
	for i, c := range byLog {
		share := room/(len(byLog)-i) - member
		if size(c.Log) > share {
			r := []rune(c.Log)
			c.Log = string(r[sort.Search(len(r), func(n int) bool { return size(string(r[n:])) <= share }):])
		}
		room -= member + size(c.Log)
	}
}

// again keeps e in the outbox and sends it again after the backoff. When limited, a
// try that fails eventRetryFor after e was queued drops it instead.
func (s *eventSender) again(e eventEntry, now time.Time, err error, limited bool) {
	if limited && now.Sub(time.Unix(0, e.Queued)) >= eventRetryFor {
		s.dropUndelivered(e, false)
		s.log.Warn("a work item event was not delivered within 24 hours, so serve dropped it", slog.String("kind", e.Kind), slog.String("key", e.Key), slog.String("error", err.Error()))
		return
	}
	k := e.outboxKey()
	t := s.tries[k]
	if t.queued != e.Queued || t.backoff == 0 {
		t = eventTry{queued: e.Queued, backoff: eventFirstBackoff}
	} else {
		t.backoff = min(2*t.backoff, eventMaxBackoff)
	}
	t.next = now.Add(t.backoff)
	s.tries[k] = t
	s.log.Warn("sending a work item event failed; serve sends it again", slog.String("kind", e.Kind), slog.String("key", e.Key), slog.Duration("in", t.backoff), slog.String("error", err.Error()))
}

// drop removes e from the outbox, unless a newer event replaced it.
func (s *eventSender) drop(e eventEntry) {
	if err := s.outbox.remove(e); err != nil {
		s.log.Error("removing a work item event from the outbox", slog.String("kind", e.Kind), slog.String("key", e.Key), slog.String("error", err.Error()))
	}
}

// dropUndelivered removes e, which Qory Apiary did not take, from the outbox, see
// [eventSender.drop], and calls dropped with it and refused.
func (s *eventSender) dropUndelivered(e eventEntry, refused bool) {
	s.drop(e)
	if s.dropped != nil {
		s.dropped(e, refused)
	}
}

// notServed is whether err is Qory Apiary's 404, signed or not: it does not take work
// item events yet.
func notServed(err error) bool {
	var u *unsignedError
	return refusedAs(err, http.StatusNotFound, "") || errors.As(err, &u) && u.status == http.StatusNotFound
}
