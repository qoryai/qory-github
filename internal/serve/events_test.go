package serve

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github/internal/store"
)

// The texts of the test's events that no line may hold.
const (
	eventSummary = "a summary that must not be logged"
	commentText  = "a comment that must not be logged"
)

// eventsEnv is an outbox and its sender, which sends to a fake Qory Apiary on a clock
// that moves only when the test moves it, or when the client waits out a 429.
type eventsEnv struct {
	st     *store.Store
	apiary *fakeApiary
	client *Apiary
	out    *outbox
	sender *eventSender
	log    *syncBuffer

	mu        sync.Mutex
	now       time.Time
	slept     []time.Duration
	delivered []eventEntry
	// refused is, for each event dropped undelivered, whether it was refused.
	refused  []bool
	unlinked []string
	ended    []string
	// watched are the subjects of the pull requests serve watches, by repository#number.
	watched map[string]eventSubject
}

// octoApp is the collection ref of the test's repository, octo/app.
var octoApp = refOf("octo/app")

func newEventsEnv(t *testing.T, dir string) *eventsEnv {
	t.Helper()
	e := &eventsEnv{st: openStore(t, dir), log: &syncBuffer{}, now: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)}
	e.watched = map[string]eventSubject{octoApp + "#7": {ChangeRequestID: "av_0123456789abcdef", Target: contracts.Target{
		Collection: octoApp, Address: &contracts.TargetAddress{System: "github.com", Path: "octo/app"},
	}}}
	access := newKey(t)
	e.apiary = newFakeApiary(t, access)
	logger := slog.New(slog.NewJSONHandler(e.log, nil))
	e.client = e.apiary.client(access)
	e.client.Log = logger
	e.client.Now = e.clock
	e.client.Sleep = func(_ context.Context, d time.Duration) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.slept = append(e.slept, d)
		e.now = e.now.Add(d)
		return nil
	}
	e.client.Unlinked = func(ref string, _ uint64) { e.mu.Lock(); e.unlinked = append(e.unlinked, ref); e.mu.Unlock() }
	e.client.Ended = func(c string) { e.mu.Lock(); e.ended = append(e.ended, c); e.mu.Unlock() }
	e.client.ConnectionOf = func(string) string { return testConnection }
	e.out = newOutbox(e.st, e.clock, func() string { return testSlug })
	e.sender = e.newSender(e.out)
	t.Cleanup(func() {
		for _, text := range []string{eventSummary, commentText} {
			if strings.Contains(e.log.String(), text) {
				t.Errorf("the log holds %q: %s", text, e.log.String())
			}
		}
	})
	return e
}

// newSender is a sender of out to the fake, with no memory of an earlier one.
func (e *eventsEnv) newSender(out *outbox) *eventSender {
	return &eventSender{outbox: out, apiary: e.client, log: e.client.Log,
		subject: func(repository string, number int) (eventSubject, bool, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			s, ok := e.watched[repository+"#"+strconv.Itoa(number)]
			return s, ok, nil
		},
		delivered: func(en eventEntry) { e.mu.Lock(); e.delivered = append(e.delivered, en); e.mu.Unlock() },
		dropped:   func(_ eventEntry, refused bool) { e.mu.Lock(); e.refused = append(e.refused, refused); e.mu.Unlock() },
	}
}

func (e *eventsEnv) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *eventsEnv) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

func (e *eventsEnv) deliveredCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.delivered)
}

// queue puts en in the outbox.
func (e *eventsEnv) queue(t *testing.T, en eventEntry) {
	t.Helper()
	if err := e.out.queue(en); err != nil {
		t.Fatal(err)
	}
}

// waiting are the events in the outbox.
func (e *eventsEnv) waiting(t *testing.T) []eventEntry {
	t.Helper()
	got, _, err := e.out.waiting()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// conflicted is the event that the pull request 7 of octo/app conflicts at key.
func conflicted(key, state string) eventEntry {
	return eventEntry{Repository: octoApp, Number: 7, Kind: contracts.EventChangeConflicted, Key: key, State: state, Summary: eventSummary}
}

// baseFailed is the event that the checks of main of octo/app fail at key.
func baseFailed(key string) eventEntry {
	return eventEntry{Repository: octoApp, Base: "main", Kind: contracts.EventChangeBaseFailed, Key: key, State: contracts.EventOpen, Summary: eventSummary}
}

// commented is the event of a comment on the pull request 7 of octo/app.
func commented() eventEntry {
	return eventEntry{Repository: octoApp, Number: 7, Kind: contracts.EventChangeReviewCommented, Key: "IC_kwDOAbc123", State: contracts.EventOpen, Summary: eventSummary,
		Comment: &contracts.EventComment{AuthorName: "dana", Text: commentText, URL: "https://github.com/octo/app/pull/7#issuecomment-1"}}
}

// TestAWorkItemEventIsSentWithItsSubjectAndDeliveredOnce sends the event of a pull
// request, of a base branch and of a comment, and checks each request's subject, that a
// 204 calls delivered once and empties the outbox, and that nothing is sent again.
func TestAWorkItemEventIsSentWithItsSubjectAndDeliveredOnce(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	e.queue(t, baseFailed("ccc"))
	e.queue(t, commented())
	for range 3 {
		if wait := e.sender.step(context.Background()); wait != 0 {
			t.Fatalf("waited %v with events in the outbox", wait)
		}
	}
	if wait := e.sender.step(context.Background()); wait != eventIdle {
		t.Errorf("waited %v with an empty outbox", wait)
	}
	sent := e.apiary.sent(routeWorkItemEvents)
	if len(sent) != 3 || len(e.waiting(t)) != 0 || e.deliveredCount() != 3 {
		t.Fatalf("sent %d, %d wait, %d delivered", len(sent), len(e.waiting(t)), e.deliveredCount())
	}
	pr, base, comment := sent[0].body, sent[1].body, sent[2].body
	target, _ := pr["target"].(map[string]any)
	if pr["kind"] != contracts.EventChangeConflicted || pr["key"] != "aaa/bbb" || pr["state"] != "open" || pr["change_request_id"] != "av_0123456789abcdef" ||
		target["collection"] != octoApp || pr["collection_ref"] != nil || pr["comment"] != nil {
		t.Errorf("the pull request's event: %v", pr)
	}
	if base["collection_ref"] != octoApp || base["change_request_id"] != nil || base["target"] != nil {
		t.Errorf("the base's event: %v", base)
	}
	if c, _ := comment["comment"].(map[string]any); c["text"] != commentText || c["author_name"] != "dana" {
		t.Errorf("the comment's event: %v", comment)
	}
	if e.delivered[0].Kind != contracts.EventChangeConflicted || e.delivered[1].Base != "main" {
		t.Errorf("delivered %v", e.delivered)
	}
}

// TestEachAnswerToAWorkItemEvent has Qory Apiary answer an event each way, and checks
// whether the event waits, whether delivered is called, and what the answer changes.
func TestEachAnswerToAWorkItemEvent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		unsigned bool
		// base sends the event of a base branch, which names a collection.
		base bool
		// comment sends the event of a comment, whose text no line holds.
		comment  bool
		kept     bool
		refused  bool
		logged   string
		unlinked bool
		ended    bool
	}{
		{name: "400", status: 400, body: `{"error":"invalid_request"}`, refused: true, logged: "refused"},
		{name: "403 forbidden", status: 403, body: `{"error":"forbidden"}`, refused: true, logged: "refused"},
		{name: "413", status: 413, body: `{"error":"too_large"}`, refused: true, logged: "refused"},
		{name: "413 unsigned", status: 413, unsigned: true, kept: true, logged: "sends it again"},
		{name: "409 connection_ended", status: 409, body: `{"error":"connection_ended"}`, base: true, logged: "refused", ended: true},
		{name: "409 collection_not_linked", status: 409, body: `{"error":"collection_not_linked"}`, base: true, logged: "refused", unlinked: true},
		{name: "409 connection_suspended", status: 409, body: `{"error":"connection_suspended"}`, base: true, kept: true, logged: "sends it again"},
		{name: "409 with no code", status: 409, body: `not a refusal`, kept: true, logged: "sends it again"},
		{name: "403 with no code", status: 403, body: ``, kept: true, logged: "sends it again"},
		{name: "404", status: 404, body: `{"error":"not_found"}`, logged: "does not take work item events yet"},
		{name: "404 unsigned", status: 404, unsigned: true, logged: "does not take work item events yet"},
		{name: "503", status: 503, body: `{"error":"unavailable"}`, kept: true, logged: "sends it again"},
		{name: "204 unsigned", status: 204, unsigned: true, kept: true, logged: "sends it again"},
		{name: "401", status: 401, body: `{"error":"unauthorized"}`, kept: true, logged: "answered 401"},
		{name: "400 to a comment", status: 400, body: `{"error":"invalid_request"}`, comment: true, refused: true, logged: "refused"},
		{name: "503 to a comment", status: 503, body: `{"error":"unavailable"}`, comment: true, kept: true, logged: "sends it again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
			e.apiary.refuse = func(string, int) (int, string) {
				if tc.status == 204 {
					return 0, ""
				}
				return tc.status, tc.body
			}
			e.apiary.unsigned = func(string, int) bool { return tc.unsigned }
			en := conflicted("aaa/bbb", contracts.EventOpen)
			if tc.base {
				en = baseFailed("ccc")
			}
			if tc.comment {
				en = commented()
			}
			e.queue(t, en)
			e.sender.step(context.Background())
			if n := len(e.apiary.sent(routeWorkItemEvents)); n != 1 {
				t.Fatalf("sent %d", n)
			}
			if kept := len(e.waiting(t)) == 1; kept != tc.kept {
				t.Errorf("kept %v", kept)
			}
			if e.deliveredCount() != 0 {
				t.Errorf("delivered %v", e.delivered)
			}
			if !strings.Contains(e.log.String(), tc.logged) {
				t.Errorf("the log has no %q: %s", tc.logged, e.log.String())
			}
			if tc.logged == "refused" && (!strings.Contains(e.log.String(), `"kind":"`+en.Kind+`"`) || !strings.Contains(e.log.String(), `"key":"`+en.Key+`"`)) {
				t.Errorf("the log does not name the kind and the key: %s", e.log.String())
			}
			if (len(e.unlinked) == 1 && e.unlinked[0] == octoApp) != tc.unlinked || (len(e.ended) == 1 && e.ended[0] == testConnection) != tc.ended {
				t.Errorf("unlinked %v, ended %v", e.unlinked, e.ended)
			}
			if !tc.kept {
				if !slices.Equal(e.refused, []bool{tc.refused}) {
					t.Errorf("dropped as refused %v, want %v", e.refused, tc.refused)
				}
				return
			}
			// A kept event is sent again after the first backoff, not before.
			if wait := e.sender.step(context.Background()); wait != eventFirstBackoff {
				t.Errorf("waits %v", wait)
			}
			e.advance(eventFirstBackoff)
			e.sender.step(context.Background())
			if n := len(e.apiary.sent(routeWorkItemEvents)); n != 2 {
				t.Errorf("sent %d after the backoff", n)
			}
		})
	}
}

// TestAWorkItemEventThatFailsIsDroppedAfter24Hours has Qory Apiary answer 503 to
// every try, and checks the waits double from 2 seconds to 5 minutes, and the event is
// dropped at the first try 24 hours after it was queued, with a line.
func TestAWorkItemEventThatFailsIsDroppedAfter24Hours(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.apiary.refuse = func(string, int) (int, string) { return 503, `{"error":"unavailable"}` }
	queued := e.clock()
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	var waits []time.Duration
	for len(e.waiting(t)) == 1 {
		wait := e.sender.step(context.Background())
		if wait == 0 {
			continue
		}
		waits = append(waits, wait)
		e.advance(wait)
	}
	if len(waits) < 9 || waits[0] != 2*time.Second || waits[1] != 4*time.Second || waits[8] != eventMaxBackoff || waits[len(waits)-1] != eventMaxBackoff {
		t.Errorf("waits %v", waits[:min(len(waits), 10)])
	}
	if took := e.clock().Sub(queued); took < eventRetryFor || took > eventRetryFor+eventMaxBackoff {
		t.Errorf("dropped after %v", took)
	}
	if !strings.Contains(e.log.String(), "not delivered within 24 hours") || e.deliveredCount() != 0 {
		t.Errorf("log %s", e.log.String())
	}
}

// TestASuspendedConnectionKeepsTheEvent has Qory Apiary answer 409
// connection_suspended past 24 hours, and checks the event still waits, then is
// delivered once the connection is back.
func TestASuspendedConnectionKeepsTheEvent(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	suspended := true
	e.apiary.refuse = func(string, int) (int, string) {
		if suspended {
			return 409, `{"error":"connection_suspended"}`
		}
		return 0, ""
	}
	e.queue(t, baseFailed("ccc"))
	e.sender.step(context.Background())
	e.advance(25 * time.Hour)
	e.sender.step(context.Background())
	if len(e.waiting(t)) != 1 {
		t.Fatal("the event was dropped")
	}
	suspended = false
	e.advance(eventMaxBackoff)
	e.sender.step(context.Background())
	if len(e.waiting(t)) != 0 || e.deliveredCount() != 1 {
		t.Errorf("%d wait, %d delivered", len(e.waiting(t)), e.deliveredCount())
	}
}

// TestA429IsWaitedOutBeforeTheEventIsSentAgain has Qory Apiary answer 429 with
// Retry-After 7, once and then for good, and checks the waits.
func TestA429IsWaitedOutBeforeTheEventIsSentAgain(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.apiary.retryAfter = "7"
	limited := 1
	e.apiary.refuse = func(_ string, n int) (int, string) {
		if n <= limited {
			return 429, `{"error":"rate_limited"}`
		}
		return 0, ""
	}
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	e.sender.step(context.Background())
	if e.deliveredCount() != 1 || len(e.slept) != 1 || e.slept[0] != 7*time.Second {
		t.Fatalf("delivered %d, slept %v", e.deliveredCount(), e.slept)
	}
	// A 429 that lasts past the client's tries keeps the event until the Retry-After
	// is over.
	limited = 100
	e.queue(t, conflicted("aaa/bbb", contracts.EventCleared))
	e.advance(time.Second)
	e.sender.step(context.Background())
	if len(e.waiting(t)) != 1 {
		t.Fatal("the event was dropped")
	}
	if wait := e.sender.step(context.Background()); wait != 7*time.Second {
		t.Errorf("waits %v", wait)
	}
}

// TestA404DropsTheEventAndIsLoggedOnceADay has Qory Apiary answer 404, as one that
// does not take work item events yet, and checks each event is dropped without
// delivered, with one line a day.
func TestA404DropsTheEventAndIsLoggedOnceADay(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.apiary.refuse = func(string, int) (int, string) { return 404, `` }
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	e.queue(t, baseFailed("ccc"))
	e.sender.step(context.Background())
	e.sender.step(context.Background())
	e.advance(time.Hour)
	e.queue(t, commented())
	e.sender.step(context.Background())
	if n := len(e.apiary.sent(routeWorkItemEvents)); n != 3 || len(e.waiting(t)) != 0 || e.deliveredCount() != 0 {
		t.Fatalf("sent %d, %d wait, %d delivered", n, len(e.waiting(t)), e.deliveredCount())
	}
	const line = "Qory Apiary does not take work item events yet"
	if n := strings.Count(e.log.String(), line); n != 1 {
		t.Errorf("logged %d times: %s", n, e.log.String())
	}
	e.advance(notServedEvery)
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	e.sender.step(context.Background())
	if n := strings.Count(e.log.String(), line); n != 2 {
		t.Errorf("logged %d times a day later", n)
	}
}

// TestANewerEventReplacesTheOneThatWaits queues two events of one key, and one while
// the first of another is in flight, and checks only the newest of each is sent, and a
// 204 to the one in flight leaves the newer one waiting.
func TestANewerEventReplacesTheOneThatWaits(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	e.queue(t, conflicted("aaa/bbb", contracts.EventCleared))
	if got := e.waiting(t); len(got) != 1 || got[0].State != contracts.EventCleared {
		t.Fatalf("waiting %v", got)
	}
	e.sender.step(context.Background())
	sent := e.apiary.sent(routeWorkItemEvents)
	if len(sent) != 1 || sent[0].body["state"] != "cleared" {
		t.Fatalf("sent %v", sent)
	}
	// A newer event queued while the request is in flight stays once it is answered.
	e.apiary.refuse = func(string, int) (int, string) {
		newer := baseFailed("ddd")
		newer.Summary += " again"
		if err := e.out.queue(newer); err != nil {
			t.Error(err)
		}
		return 0, ""
	}
	e.queue(t, baseFailed("ddd"))
	e.advance(time.Second)
	e.sender.step(context.Background())
	if got := e.waiting(t); len(got) != 1 || got[0].Key != "ddd" || e.deliveredCount() != 2 {
		t.Errorf("waiting %v, delivered %d", got, e.deliveredCount())
	}
}

// TestEventsOfOneKeyAreASecondApart sends two events of one key in one second, and
// checks the second waits for the next second, while another key's event is sent at
// once, and the oldest event goes first.
func TestEventsOfOneKeyAreASecondApart(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	e.advance(300 * time.Millisecond)
	e.queue(t, conflicted("aaa/bbb", contracts.EventOpen))
	e.sender.step(context.Background())
	e.queue(t, conflicted("aaa/bbb", contracts.EventCleared))
	e.queue(t, baseFailed("ccc"))
	e.sender.step(context.Background())
	sent := e.apiary.sent(routeWorkItemEvents)
	if len(sent) != 2 || sent[1].body["kind"] != contracts.EventChangeBaseFailed {
		t.Fatalf("sent %d, the second %v", len(sent), sent[len(sent)-1].body)
	}
	if wait := e.sender.step(context.Background()); wait != 700*time.Millisecond {
		t.Errorf("waits %v", wait)
	}
	e.advance(700 * time.Millisecond)
	e.sender.step(context.Background())
	sent = e.apiary.sent(routeWorkItemEvents)
	if len(sent) != 3 || sent[2].body["state"] != "cleared" {
		t.Fatalf("sent %v", sent)
	}
	first, _ := time.Parse(time.RFC3339, sent[0].body["time"].(string))
	second, _ := time.Parse(time.RFC3339, sent[2].body["time"].(string))
	if second.Sub(first) < time.Second {
		t.Errorf("times %v and %v", first, second)
	}
}

// onChecks is an event of kind, about the checks at head of the pull request number of
// octo/app.
func onChecks(number int, kind, state, head string) eventEntry {
	return eventEntry{Repository: octoApp, Number: number, Kind: kind, Key: head, State: state, Summary: eventSummary}
}

// TestAnOpenEventOnChecksWaitsForTheOlderOnes: an open event on the checks of a pull
// request is sent only after each older event on its checks is answered or dropped. Any
// other event is sent meanwhile.
func TestAnOpenEventOnChecksWaitsForTheOlderOnes(t *testing.T) {
	oldFailed, oldRunning := onChecks(7, checksKind, cleared, head1), onChecks(7, runningKind, cleared, head1)
	opened, other, conflict, comment := onChecks(7, runningKind, open, head2), onChecks(8, runningKind, open, head2), conflicted("aaa/bbb", open), commented()
	for _, tc := range []struct {
		name string
		// first is sent before the others are queued, in the same second.
		first  []eventEntry
		queued []eventEntry
		// status is Qory Apiary's answer to the first event sent.
		status int
		// now is sent before the clock moves, and later after it.
		now, later []eventEntry
	}{
		{name: "the cleared event fails", queued: []eventEntry{oldFailed, opened, other, conflict, comment}, status: 503,
			now: []eventEntry{oldFailed, other, conflict, comment}, later: []eventEntry{oldFailed, opened}},
		{name: "the cleared event waits for the next second", first: []eventEntry{onChecks(7, runningKind, open, head1)}, queued: []eventEntry{oldRunning, onChecks(7, checksKind, open, head2), comment},
			now: []eventEntry{comment}, later: []eventEntry{oldRunning, onChecks(7, checksKind, open, head2)}},
		{name: "the cleared event is refused", queued: []eventEntry{oldFailed, opened}, status: 400, now: []eventEntry{oldFailed, opened}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
			e.watched[octoApp+"#8"] = e.watched[octoApp+"#7"]
			e.apiary.refuse = func(_ string, n int) (int, string) {
				if n == 1 && tc.status != 0 {
					return tc.status, `{"error":"invalid_request"}`
				}
				return 0, ""
			}
			send := func(when string, want []eventEntry) {
				t.Helper()
				before := len(sentEvents(e))
				for e.sender.step(context.Background()) == 0 {
				}
				var wanted []event
				for _, w := range want {
					wanted = append(wanted, event{w.Kind, w.State, w.Key, ""})
				}
				if got := sentEvents(e)[before:]; !slices.Equal(got, wanted) {
					t.Errorf("%s: sent %v, want %v", when, got, wanted)
				}
			}
			for _, en := range tc.first {
				e.queue(t, en)
			}
			send("first", tc.first)
			for _, en := range tc.queued {
				e.queue(t, en)
			}
			send("now", tc.now)
			e.advance(eventFirstBackoff)
			send("later", tc.later)
		})
	}
}

// TestTheEventOfAPullRequestNotWatchedIsDropped queues the event of a pull request
// serve does not watch, and checks nothing is sent.
func TestTheEventOfAPullRequestNotWatchedIsDropped(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	en := conflicted("aaa/bbb", contracts.EventOpen)
	en.Number = 8
	e.queue(t, en)
	e.sender.step(context.Background())
	if n := len(e.apiary.sent(routeWorkItemEvents)); n != 0 || len(e.waiting(t)) != 0 || !strings.Contains(e.log.String(), "no longer watches") {
		t.Errorf("sent %d, log %s", n, e.log.String())
	}
}

// stopAfter is a transport that reads each answer whole, then calls stop, as serve
// stopping just after Qory Apiary answered.
type stopAfter struct{ stop context.CancelFunc }

func (s stopAfter) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	s.stop()
	return resp, err
}

// TestAnEventTakenAsServeStopsLeavesTheOutbox has serve stop once Qory Apiary answered
// 204 to an event, and checks the event left the outbox and counts as delivered, so it
// is not sent again at the next start.
func TestAnEventTakenAsServeStopsLeavesTheOutbox(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	ctx, cancel := context.WithCancel(context.Background())
	e.client.HTTP = &http.Client{Transport: stopAfter{cancel}}
	e.queue(t, baseFailed("ccc"))
	e.sender.step(ctx)
	if ctx.Err() == nil || len(e.apiary.sent(routeWorkItemEvents)) != 1 {
		t.Fatal("the event was not sent as serve stops")
	}
	if n := len(e.waiting(t)); n != 0 || e.deliveredCount() != 1 {
		t.Errorf("%d events wait, %d delivered", n, e.deliveredCount())
	}
}

// TestTheOutboxWaitsAcrossARestart queues events, closes the store, and checks a new
// sender on the store opened again sends them, and one queued while it runs.
func TestTheOutboxWaitsAcrossARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	first, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := newOutbox(first, nil, func() string { return testSlug }).queue(conflicted("aaa/bbb", contracts.EventOpen)); err != nil {
		t.Fatal(err)
	}
	if err := newOutbox(first, nil, func() string { return testSlug }).queue(baseFailed("ccc")); err != nil {
		t.Fatal(err)
	}
	first.Close()
	e := newEventsEnv(t, dir)
	e.client.Now = nil
	e.out.now = nil
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.sender.run(ctx) }()
	defer func() { cancel(); <-done }()
	eventually(t, "the events sent", func() bool { return e.deliveredCount() == 2 })
	e.queue(t, commented())
	eventually(t, "the event queued while it runs sent", func() bool { return e.deliveredCount() == 3 })
	if got := e.apiary.sent(routeWorkItemEvents); got[0].body["kind"] != contracts.EventChangeConflicted || got[2].body["kind"] != contracts.EventChangeReviewCommented {
		t.Errorf("sent %v", got)
	}
}

// TestAnEventNamesAPullRequestOrABase checks the outbox refuses an event that names
// neither or both, and its keys.
func TestAnEventNamesAPullRequestOrABase(t *testing.T) {
	e := newEventsEnv(t, filepath.Join(t.TempDir(), "state"))
	both := conflicted("aaa/bbb", contracts.EventOpen)
	both.Base = "main"
	for _, en := range []eventEntry{both, {Repository: octoApp, Kind: contracts.EventChangeConflicted, Key: "k"}, {Number: 7, Kind: contracts.EventChangeConflicted, Key: "k"}} {
		if e.out.queue(en) == nil {
			t.Errorf("queued %v", en)
		}
	}
	if got := conflicted("aaa/bbb", "open").outboxKey(); got != octoApp+"#7|change.conflicted|aaa/bbb" {
		t.Errorf("key %q", got)
	}
	if got := baseFailed("ccc").outboxKey(); got != octoApp+"|main|change.base_failed|ccc" {
		t.Errorf("key %q", got)
	}
}

// TestServeSendsTheEventsThatWaitInTheOutbox queues an event in serve's store before
// it starts, and checks serve sends it once it serves, and drops it from the outbox. The
// sender sends one event at a time, oldest first, so a second event queued after it,
// the comment of a pull request serve does not watch, which the sender drops with a
// line and sends nothing for, shows that the first left the outbox: serve stops only
// after that line.
func TestServeSendsTheEventsThatWaitInTheOutbox(t *testing.T) {
	s, apiary := checkSettings(t, newAppGitHub(t), nil)
	st, err := store.Open(s.StateDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	out := newOutbox(st, nil, func() string { return testSlug })
	err = errors.Join(out.queue(baseFailed("ccc")), out.queue(commented()))
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	_, log, stop := runWith(t, s, Options{feedSleep: shortSleep})
	eventually(t, "the outbox sent", func() bool {
		return strings.Contains(log.String(), "serve no longer watches the pull request of a work item event")
	})
	stop()
	if n := len(apiary.sent(routeWorkItemEvents)); n != 1 {
		t.Errorf("%d events sent, want 1", n)
	}
	st = openStore(t, s.StateDir)
	if got, _, err := newOutbox(st, nil, func() string { return testSlug }).waiting(); err != nil || len(got) != 0 {
		t.Errorf("waiting %v, %v", got, err)
	}
}
