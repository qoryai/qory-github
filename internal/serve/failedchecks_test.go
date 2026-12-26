package serve

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

const (
	// logsToken is the token of the fake GitHub that reads the logs of jobs.
	logsToken = "ghs_onlyforthelogs"
	// checkLog is the output of a failed step, which no line and no entry of the store has.
	checkLog = "total_test: want 3, got 2"
)

// applyFailed applies the reads of the pull request 7 at head1 whose checks names failed.
func applyFailed(t *testing.T, e *eventsEnv, names ...string) {
	t.Helper()
	reads := watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head1, nil), Checks: failedChecks(names...)}}}
	if err := e.out.applyWatch(octoApp, reads); err != nil {
		t.Fatal(err)
	}
}

// sentChecks are the names of the failed checks of each event sent, joined with a space,
// after its state.
func sentChecks(t *testing.T, e *eventsEnv) []string {
	t.Helper()
	var out []string
	for _, s := range e.apiary.sent(routeWorkItemEvents) {
		var ev contracts.WorkItemEvent
		if err := json.Unmarshal(s.raw, &ev); err != nil {
			t.Fatal(err)
		}
		line := ev.State + ":"
		for _, c := range ev.FailedChecks {
			line += " " + c.Name
		}
		out = append(out, line)
	}
	return out
}

func wantSent(t *testing.T, e *eventsEnv, when string, want ...string) {
	t.Helper()
	sendAll(t, e)
	if got := sentChecks(t, e); !slices.Equal(got, want) {
		t.Fatalf("%s: sent %q, want %q", when, got, want)
	}
}

// TestAnotherFailedCheckSendsTheEventAgain: the event is sent again, with the same key,
// the whole list, a later time and the new summary, when another check of the head fails,
// and not when nothing is new, when a check of the list passes, or after a restart. A
// cleared event has no list.
func TestAnotherFailedCheckSendsTheEventAgain(t *testing.T) {
	e := watchEnv(t)
	applyFailed(t, e, "build")
	wantSent(t, e, "the first", "open: build")
	applyFailed(t, e, "build")
	wantSent(t, e, "nothing new", "open: build")
	applyFailed(t, e, "test", "build")
	wantSent(t, e, "another check", "open: build", "open: build test")
	sent := e.apiary.sent(routeWorkItemEvents)
	first, second := sent[0].body, sent[1].body
	if first["key"] != head1 || second["key"] != head1 || second["summary"] != "2 checks failed on the pull request: test, build." {
		t.Errorf("the events %v and %v", first, second)
	}
	if a, b := first["time"].(string), second["time"].(string); b <= a {
		t.Errorf("the time %s is not later than %s", b, a)
	}
	applyFailed(t, e, "test")
	wantSent(t, e, "one passes", "open: build", "open: build test")
	e.out = newOutbox(e.st, e.clock, func() string { return testSlug })
	applyFailed(t, e, "test", "build")
	wantSent(t, e, "after a restart", "open: build", "open: build test")
	if err := e.out.applyWatch(octoApp, watchReads{Pulls: map[int]pullReads{7: {Checks: checksIn(github.ChecksPassed)}}}); err != nil {
		t.Fatal(err)
	}
	wantSent(t, e, "the checks pass", "open: build", "open: build test", "cleared:")
	applyFailed(t, e, "build")
	wantSent(t, e, "it fails again", "open: build", "open: build test", "cleared:", "open: build")
}

// TestMoreThanFiveFailedChecksSendOnce: the event lists five, and is not sent again while
// they fail, whatever the order GitHub returns and however many others fail.
func TestMoreThanFiveFailedChecksSendOnce(t *testing.T) {
	e := watchEnv(t)
	applyFailed(t, e, "a", "b", "c", "d", "e", "f", "g")
	wantSent(t, e, "seven", "open: a b c d e")
	applyFailed(t, e, "h", "g", "f", "e", "d", "c", "b", "a")
	applyFailed(t, e, "g", "a", "f", "e", "d", "c", "b")
	wantSent(t, e, "another order", "open: a b c d e")
}

// TestAWaitingEventIsReplacedWhenAnotherCheckFails: the event that waits has the newer
// list, and one event is sent.
func TestAWaitingEventIsReplacedWhenAnotherCheckFails(t *testing.T) {
	e := watchEnv(t)
	applyFailed(t, e, "build")
	applyFailed(t, e, "build", "test")
	wantSent(t, e, "both", "open: build test")
}

// TestADroppedListIsSentAgain: a list that Qory Apiary did not take for a passing reason
// is queued by the next read, and one that it refused is not.
func TestADroppedListIsSentAgain(t *testing.T) {
	for _, refused := range []bool{false, true} {
		e := watchEnv(t)
		applyFailed(t, e, "build")
		sendAll(t, e)
		applyFailed(t, e, "build", "test")
		waits := e.waiting(t)
		if len(waits) != 1 {
			t.Fatalf("%d events wait", len(waits))
		}
		e.sender.dropUndelivered(waits[0], refused)
		applyFailed(t, e, "build", "test")
		if got := len(e.waiting(t)); (got == 0) != refused {
			t.Errorf("refused %t: %d events wait", refused, got)
		}
	}
}

// TestAnOpenEventWithoutAListIsSentAgainOnce: a record of an earlier serve has the open key
// and no list, so the next read sends the event once with its list.
func TestAnOpenEventWithoutAListIsSentAgainOnce(t *testing.T) {
	e := watchEnv(t)
	if err := updateWatched(e.st, octoApp, e.clock(), func(w *watched) error {
		w.Drafts[7].HeadSHA, w.Drafts[7].Open = head1, map[string][]string{checksKind: {head1}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	applyFailed(t, e, "build")
	wantSent(t, e, "the first read", "open: build")
	applyFailed(t, e, "build")
	wantSent(t, e, "the second read", "open: build")
}

// TestARefusedEventIsNotSentForAnotherCheck: once Qory Apiary refused the event of a head,
// another check that fails there queues nothing.
func TestARefusedEventIsNotSentForAnotherCheck(t *testing.T) {
	e := watchEnv(t)
	applyFailed(t, e, "build")
	e.sender.dropUndelivered(e.waiting(t)[0], true)
	applyFailed(t, e, "build", "test")
	if got := e.waiting(t); len(got) != 0 {
		t.Errorf("queued %v", got)
	}
}

// TestASecondCheckOfTheSameNameIsSent: jobs of two workflows can have one name. The second
// one that fails sends the event again, and a job that runs again, with a new id, does not.
func TestASecondCheckOfTheSameNameIsSent(t *testing.T) {
	e := watchEnv(t)
	apply := func(ids ...int64) {
		t.Helper()
		c := failedChecks()
		for _, id := range ids {
			c.Failed = append(c.Failed, github.FailedCheck{Name: "test", ID: id, App: "github-actions"})
		}
		if err := e.out.applyWatch(octoApp, watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head1, nil), Checks: c}}}); err != nil {
			t.Fatal(err)
		}
	}
	apply(501)
	wantSent(t, e, "the first", "open: test")
	apply(601)
	wantSent(t, e, "it runs again", "open: test")
	apply(601, 502)
	wantSent(t, e, "the second", "open: test", "open: test test")
	apply(602, 603)
	wantSent(t, e, "both run again", "open: test", "open: test test")
}

// TestACheckIsListedByItsNameOnOneLine: a name is cut to the contract's 300 characters on
// one line, and a check with no visible name is left out.
func TestACheckIsListedByItsNameOnOneLine(t *testing.T) {
	list, added := listChecks([]github.FailedCheck{{Name: "\u200b\n"}, {Name: "unit\ntests"}, {Name: strings.Repeat("é", 301)}}, nil)
	if !added || len(list) != 2 || list[0].Name != "unit tests" || list[1].Name != strings.Repeat("é", 299)+"…" {
		t.Errorf("%t, %v", added, list)
	}
}

// TestTheLogsAreReadAsTheEventIsSentAndNeverKept: each try reads the logs, a check
// without a log has its name alone, and neither the store nor the log of serve has a log.
func TestTheLogsAreReadAsTheEventIsSentAndNeverKept(t *testing.T) {
	e := watchEnv(t)
	read := 0
	e.sender.logs = func(_ context.Context, ref string, checks []github.FailedCheck) []string {
		read++
		if want := failedChecks("build", "test").Failed; ref != octoApp || !reflect.DeepEqual(checks, want) {
			t.Errorf("the logs of %v in %s", checks, ref)
		}
		return []string{checkLog, ""}
	}
	e.apiary.refuse = func(_ string, n int) (int, string) {
		if n == 1 {
			return 503, `{"error":"unavailable"}`
		}
		return 0, ""
	}
	applyFailed(t, e, "build", "test")
	if read != 0 {
		t.Fatalf("the logs were read before the event is sent")
	}
	e.sender.step(context.Background())
	if len(e.waiting(t)) != 1 || read != 1 {
		t.Fatalf("%d events wait, the logs were read %d times", len(e.waiting(t)), read)
	}
	for _, ns := range []string{nsEventsOut, nsWatched} {
		if err := e.st.Each(ns, func(key string, v []byte) error {
			if strings.Contains(string(v), checkLog) {
				t.Errorf("the store's entry %s has the log: %s", key, v)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	sendAll(t, e)
	sent := e.apiary.sent(routeWorkItemEvents)
	want := []any{map[string]any{"name": "build", "log": checkLog}, map[string]any{"name": "test"}}
	if got := sent[len(sent)-1].body["failed_checks"]; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	if strings.Contains(e.log.String(), checkLog) {
		t.Errorf("serve logged the log: %s", e.log.String())
	}
}

// TestLongLogsAreShortenedFromTheirStart: five logs whose characters JSON escapes are
// shortened so the request stays under the contract's limit, and a short one stays whole.
func TestLongLogsAreShortenedFromTheirStart(t *testing.T) {
	e := watchEnv(t)
	long := strings.Repeat("<é漢🙂\x01", 65536/5)
	e.sender.logs = func(context.Context, string, []github.FailedCheck) []string {
		return []string{long + "1", checkLog, long + "2", long + "3", long + "4"}
	}
	applyFailed(t, e, "a", "b", "c", "d", "e")
	sendAll(t, e)
	sent := e.apiary.sent(routeWorkItemEvents)
	if len(sent) != 1 {
		t.Fatalf("sent %d", len(sent))
	}
	if n := len(sent[0].raw); n >= contracts.MaxRequest || n < contracts.MaxRequest-200 {
		t.Errorf("the request has %d bytes, the limit is %d", n, contracts.MaxRequest)
	}
	var ev contracts.WorkItemEvent
	if err := json.Unmarshal(sent[0].raw, &ev); err != nil {
		t.Fatal(err)
	}
	for i, end := range []string{"1", checkLog, "2", "3", "4"} {
		log := ev.FailedChecks[i].Log
		if i == 1 && log != checkLog || i != 1 && (!strings.HasSuffix(long+end, log) || len(log) < 1000) {
			t.Errorf("the log %d has %d bytes and ends with %q", i, len(log), log[max(0, len(log)-10):])
		}
	}
}

// jobRun is a check run of GitHub Actions named name that failed, whose job is id.
func jobRun(name string, id int) map[string]any {
	r := failedRun(name)
	r["id"], r["app"] = id, map[string]any{"slug": "github-actions"}
	return r
}

// logHostOn has the adapter's client reach every host but the fake GitHub at a server that
// answers body.
func logHostOn(t *testing.T, w *wired, body string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the host of the logs got a credential")
		}
		io.WriteString(rw, body)
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	w.adapter.GitHub.HTTP = &http.Client{Transport: &http.Transport{
		// The certificate of the test server is for example.com.
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if "http://"+addr != w.gh.srv.URL {
				addr = srv.Listener.Addr().String()
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
}

// TestAFailedCheckIsSentWithTheLogOfItsJob has GitHub deliver a pull request whose checks
// failed: the log of a job is in the event, a job whose log is gone, a check of another App
// and a commit status have their names alone, and only the logs' token reads the jobs.
func TestAFailedCheckIsSentWithTheLogOfItsJob(t *testing.T) {
	w := newWatchWired(t)
	logHostOn(t, w, "2026-12-08T12:00:02.2000000Z ##[group]Run make test\n2026-12-08T12:00:03.0000000Z "+checkLog+"\n2026-12-08T12:00:09.1000000Z ##[error]Process completed with exit code 1.\n2026-12-08T12:00:09.2000000Z Post job cleanup.\n")
	w.watchPull(t, 1, sha(5), "main", nil)
	job := `{"steps":[{"name":"Test","conclusion":"failure","started_at":"2026-12-08T12:00:02Z","completed_at":"2026-12-08T12:00:09Z"}]}`
	const signed = "https://results1.blob.core.windows.net/logs/job.txt?sig=mustnotleak"
	w.fake(func(f *watchFake) {
		f.tips["main"] = sha(6)
		f.runs[sha(5)] = []map[string]any{jobRun("test", 501), jobRun("lint", 502), failedRun("scan")}
		f.statuses[sha(5)] = []map[string]any{{"context": "ci/ext", "state": "failure"}}
		f.jobs["501"], f.jobs["502"], f.logAt["501"] = job, job, signed
	})
	w.deliverDone(t, "pull_request", guidOf(1), pullEvent("synchronize", 1))
	got := w.eventsSent(t, 1)[0]
	want := []contracts.EventFailedCheck{
		{Name: "test", Log: "##[group]Run make test\n" + checkLog + "\n##[error]Process completed with exit code 1."},
		{Name: "lint"}, {Name: "scan"}, {Name: "ci/ext"},
	}
	if !reflect.DeepEqual(got.FailedChecks, want) {
		t.Errorf("the failed checks %q, want %q", got.FailedChecks, want)
	}
	w.fake(func(f *watchFake) {
		if len(f.logAuth) != 4 || slices.ContainsFunc(f.logAuth, func(a string) bool { return a != "Bearer "+logsToken }) {
			t.Errorf("the jobs were read with %q", f.logAuth)
		}
	})
	for _, secret := range []string{checkLog, "mustnotleak", logsToken} {
		if strings.Contains(w.log.String(), secret) {
			t.Errorf("serve logged %q: %s", secret, w.log.String())
		}
	}
}

// TestARefusedLogTokenChangesNothingElse: GitHub refuses the token for the logs, or a read
// with it. The event is sent without a log, the token that watches stays in use, the
// installation stays linked, and the next delivery is handled.
func TestARefusedLogTokenChangesNothingElse(t *testing.T) {
	for _, status := range []int{401, 403, 404, 422, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			w := newWatchWired(t)
			w.watchPull(t, 1, sha(5), "main", nil)
			w.fake(func(f *watchFake) {
				f.tips["main"], f.logMint = sha(6), status
				f.runs[sha(5)] = []map[string]any{jobRun("test", 501)}
			})
			w.deliverDone(t, "pull_request", guidOf(1), pullEvent("synchronize", 1))
			if got := w.eventsSent(t, 1)[0]; !reflect.DeepEqual(got.FailedChecks, []contracts.EventFailedCheck{{Name: "test"}}) {
				t.Errorf("the failed checks %q", got.FailedChecks)
			}
			w.adapter.mu.Lock()
			watching := len(w.adapter.watchTokens)
			w.adapter.mu.Unlock()
			if watching != 1 {
				t.Errorf("%d watch tokens are kept", watching)
			}
			if _, ok, err := linkOf(w.st, 42); err != nil || !ok {
				t.Errorf("the installation's link: %t, %v", ok, err)
			}
			w.fake(func(f *watchFake) { f.runs[sha(5)] = []map[string]any{jobRun("test", 501), jobRun("lint", 502)} })
			w.deliverDone(t, "pull_request", guidOf(2), pullEvent("synchronize", 1))
			w.eventsSent(t, 2)
		})
	}
}

// TestTheListedChecksAreKeptAcrossARestart: serve started again on the same store sends no
// second event for the same failed checks.
func TestTheListedChecksAreKeptAcrossARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	reads := watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head1, nil), Checks: failedChecks("build", "test")}}}
	out := newOutbox(st, nil, func() string { return testSlug })
	if err := updateWatched(st, octoApp, time.Now(), func(w *watched) error {
		w.Drafts[7] = &watchedDraft{ChangeRequestID: testChangeID, HeadBranch: testBranch, BaseBranch: "main"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := out.applyWatch(octoApp, reads); err != nil {
		t.Fatal(err)
	}
	waits, _, err := out.waiting()
	if err != nil || len(waits) != 1 {
		t.Fatalf("%d events wait, %v", len(waits), err)
	}
	watchDelivered(out, nil)(waits[0])
	if err := out.remove(waits[0]); err != nil {
		t.Fatal(err)
	}
	st.Close()
	out = newOutbox(openStore(t, dir), nil, func() string { return testSlug })
	if err := out.applyWatch(octoApp, reads); err != nil {
		t.Fatal(err)
	}
	if waits, _, err = out.waiting(); err != nil || len(waits) != 0 {
		t.Errorf("%d events wait after the restart, %v", len(waits), err)
	}
}
