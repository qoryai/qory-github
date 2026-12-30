package serve

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
)

// applyChecks applies the reads of the pull request 7 at head1 with checks.
func applyChecks(t *testing.T, e *eventsEnv, checks *github.ChecksRead) {
	t.Helper()
	if err := e.out.applyWatch(octoApp, watchReads{Pulls: map[int]pullReads{7: {Pull: pullAt(head1, nil), Checks: checks}}}); err != nil {
		t.Fatal(err)
	}
}

// TestAChangedListOfChecksIsSentAgain: change.checks_passed has every check, and is sent
// again, with the same key, the whole list and a later time, when the list changes, and
// not when GitHub returns it in another order or after a restart. Once cleared, the same
// list opens it again.
func TestAChangedListOfChecksIsSentAgain(t *testing.T) {
	e := watchEnv(t)
	applyChecks(t, e, passedChecks("test", "deploy?"))
	sendAll(t, e)
	e.out = newOutbox(e.st, e.clock, func() string { return testSlug })
	applyChecks(t, e, passedChecks("deploy?", "test"))
	if got := e.waiting(t); len(got) != 0 {
		t.Fatalf("the same checks queued %v", got)
	}
	applyChecks(t, e, passedChecks("deploy", "test"))
	e.sender.outbox = e.out
	sendAll(t, e)
	applyChecks(t, e, runningChecks())
	sendAll(t, e)
	applyChecks(t, e, passedChecks("deploy", "test"))
	sendAll(t, e)
	want := []event{{passedKind, open, head1, ""}, {passedKind, open, head1, ""}, {passedKind, cleared, head1, ""}, {runningKind, open, head1, ""},
		{runningKind, cleared, head1, ""}, {passedKind, open, head1, ""}}
	if got := sentEvents(e); !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	sent := e.apiary.sent(routeWorkItemEvents)
	list := func(deploy string) any {
		return []any{map[string]any{"name": "deploy", "state": deploy}, map[string]any{"name": "test", "state": "passed"}}
	}
	if first, second := sent[0].body["checks"], sent[1].body["checks"]; !reflect.DeepEqual(first, list("no_result")) || !reflect.DeepEqual(second, list("passed")) {
		t.Errorf("the lists %v and %v", first, second)
	}
	if a, b := sent[0].body["time"].(string), sent[1].body["time"].(string); b <= a {
		t.Errorf("the time %s is not later than %s", b, a)
	}
}

// TestAChangedListDroppedIsSentAgain: a changed list that Qory Apiary did not take for a
// passing reason is queued by the next read, and one that it refused is not.
func TestAChangedListDroppedIsSentAgain(t *testing.T) {
	for _, refused := range []bool{false, true} {
		e := watchEnv(t)
		applyChecks(t, e, passedChecks("test"))
		sendAll(t, e)
		applyChecks(t, e, passedChecks("test", "lint"))
		waits := e.waiting(t)
		if len(waits) != 1 {
			t.Fatalf("%d events wait", len(waits))
		}
		e.sender.dropUndelivered(waits[0], refused)
		applyChecks(t, e, passedChecks("test", "lint"))
		if got := len(e.waiting(t)); (got == 0) != refused {
			t.Errorf("refused %t: %d events wait", refused, got)
		}
	}
}

// TestAnEventOfAnEarlierServeIsSent: an entry that an earlier serve stored, with its
// failed checks, is sent, and the next read clears it and opens change.checks_passed.
func TestAnEventOfAnEarlierServeIsSent(t *testing.T) {
	e := watchEnv(t)
	entry := `{"repository":"` + octoApp + `","number":7,"kind":"change.checks_failed","key":"` + head1 + `","state":"open","summary":"1 check failed on the pull request: build.","checks":[{"name":"build","id":500,"app":"github-actions"}],"queued":1}`
	if err := e.st.Put(nsEventsOut, octoApp+"#7|change.checks_failed|"+head1, []byte(entry), 0); err != nil {
		t.Fatal(err)
	}
	sendAll(t, e)
	applyChecks(t, e, passedChecks("build"))
	sendAll(t, e)
	if got, want := sentEvents(e), []event{{checksKind, open, head1, ""}, {checksKind, cleared, head1, ""}, {passedKind, open, head1, ""}}; !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	if got := e.apiary.sent(routeWorkItemEvents)[0].body["failed_checks"]; !reflect.DeepEqual(got, []any{map[string]any{"name": "build"}}) {
		t.Errorf("failed_checks %v", got)
	}
}

// TestEveryCheckIsListedByItsNameOnOneLine: a name is cut to 300 characters on one line, a
// check with no visible name is left out, and checks with one name are all listed.
func TestEveryCheckIsListedByItsNameOnOneLine(t *testing.T) {
	list, _ := endedChecks(passedChecks("unit\ntests", "\u200b", "unit tests", strings.Repeat("é", 301)))
	want := []contracts.EventCheck{{Name: "unit tests", State: "passed"}, {Name: "unit tests", State: "passed"}, {Name: strings.Repeat("é", 299) + "…", State: "passed"}}
	if !slices.Equal(list, want) {
		t.Errorf("listed %v", list)
	}
}
