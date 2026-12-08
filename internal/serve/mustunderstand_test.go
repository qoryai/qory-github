package serve

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// syncEntry is a sync entry that sets the interval to seconds.
func syncEntry(seconds int) contracts.Change {
	return contracts.Change{Kind: contracts.ChangeSync, Interval: &seconds}
}

// intervalIs reports whether the store has the sync interval seconds, "" for none.
func intervalIs(w *wired, seconds string) bool {
	got, err := w.st.Get(nsAdapter, keySyncInterval)
	if errors.Is(err, store.ErrNotFound) {
		return seconds == ""
	}
	return err == nil && string(got) == seconds
}

// TestTheFeedSkipsAnEntryOfAnUnknownKindAndReadsTheNext reads a page whose middle entry
// has a kind that the contract does not define, and a member of the wrong type: the entry
// applies nothing, the entry after it is applied, the cursor moves past all of them, and
// the log says the entry is skipped.
func TestTheFeedSkipsAnEntryOfAnUnknownKindAndReadsTheNext(t *testing.T) {
	w := newWired(t, filepath.Join(t.TempDir(), "state"))
	w.apiary.add(syncEntry(1200), contracts.Change{Kind: "label", Status: "added"}, syncEntry(1800))
	w.apiary.withMembers(1, map[string]any{"interval": "soon", "extra": map[string]any{"zz": 1}})
	w.stepOK(t)
	if !intervalIs(w, "1800") || !cursorIs(w, "c_3") {
		t.Errorf("the interval or the cursor is wrong: cursor %v", cursorIs(w, "c_3"))
	}
	want := `"level":"WARN","msg":"an entry of the change feed is skipped","kind":"label"`
	if logged := w.log.String(); !strings.Contains(logged, want) {
		t.Errorf("the log %s", logged)
	}
	w.stepOK(t)
	if gets := w.apiary.sent("GET " + routeChanges); len(gets) != 2 || gets[1].target != routeChanges+"?after=c_3" {
		t.Errorf("read %v", gets)
	}
}

// TestTheFeedIgnoresAMemberItDoesNotDefine reads a sync entry with a member the entry
// does not define, and a page of the feed with one: the entry is applied.
func TestTheFeedIgnoresAMemberItDoesNotDefine(t *testing.T) {
	w := newWired(t, filepath.Join(t.TempDir(), "state"))
	w.apiary.add(syncEntry(1200))
	w.apiary.withMembers(0, map[string]any{"zz": map[string]any{"a": 1}})
	w.stepOK(t)
	if !intervalIs(w, "1200") || !cursorIs(w, "c_1") {
		t.Errorf("the interval or the cursor is wrong")
	}
}

// TestAnEntryWhoseMustUnderstandListsAPointerItDoesNotDefineIsSkipped has a sync entry
// whose must_understand lists a member the sync entry does not define: it is skipped and
// acknowledged, and the entry that lists a member it defines is applied.
func TestAnEntryWhoseMustUnderstandListsAPointerItDoesNotDefineIsSkipped(t *testing.T) {
	w := newWired(t, filepath.Join(t.TempDir(), "state"))
	first, second := syncEntry(1200), syncEntry(1800)
	first.MustUnderstand = []string{"/zz"}
	w.apiary.add(first)
	w.stepOK(t)
	if !intervalIs(w, "") || !cursorIs(w, "c_1") {
		t.Errorf("the entry is applied, or the cursor is not moved")
	}
	if logged := w.log.String(); !strings.Contains(logged, `"msg":"an entry of the change feed is skipped"`) || !strings.Contains(logged, `\"/zz\"`) {
		t.Errorf("the log %s", logged)
	}
	second.MustUnderstand = []string{"/interval"}
	w.apiary.add(second)
	w.stepOK(t)
	if !intervalIs(w, "1800") || !cursorIs(w, "c_2") {
		t.Errorf("the entry that lists /interval is not applied")
	}
}

// TestAChangeRequestWithAPointerBelowDataIsCheckedAgainstTheKind has two entries: one
// lists /data/zz, which the pull-request kind does not define, and is reported refused
// with the fix first and no request to GitHub; the other lists members of the data that
// the adapter reads, and opens its draft.
func TestAChangeRequestWithAPointerBelowDataIsCheckedAgainstTheKind(t *testing.T) {
	w := newChangeWired(t)
	refused := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
	refused.MustUnderstand = []string{"/title", "/data/branch", "/data/zz"}
	checkEntries(t, refused)
	w.apiary.add(refused)
	w.stepOK(t)
	detail := detailOf(w, 0)
	want := github.FixUndefinedData + ` The entry lists "/data/zz", which this adapter does not define.`
	if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || detail != want || utf8.RuneCountInString(github.FixUndefinedData) > 100 || utf8.RuneCountInString(detail) > 1000 {
		t.Errorf("reports %v, detail %q", r, detail)
	}
	if len(w.gh.requests) != 0 || len(w.apiary.replies()) != 0 || !cursorIs(w, "c_1") {
		t.Errorf("GitHub was asked %v, replies %+v", w.gh.requests, w.apiary.replies())
	}

	w = newChangeWired(t)
	applied := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
	applied.MustUnderstand = []string{"/data/branch", "/data/base/address/path", "/data/commits/1/address/path", "/data/steps/1/step", "/data/draft", "/data/earlier_commits", "/data/title", "/data"}
	checkEntries(t, applied)
	w.apiary.add(applied)
	w.stepOK(t)
	if len(w.gh.pullRequests("acme/widgets")) != 1 || len(w.apiary.replies()) != 1 || len(w.apiary.changeReports()) != 0 {
		t.Errorf("pull requests %d, replies %d, reports %v", len(w.gh.pullRequests("acme/widgets")), len(w.apiary.replies()), w.apiary.changeReports())
	}
}

// gitHubText matches what the detail of a failure report has for an answer of GitHub: the
// words "GitHub returned" that [github.SubmitRefused.Detail] writes, "HTTP", or a phrase
// such as "status 404". It does not match a number in a pointer such as /x/404.
var gitHubText = regexp.MustCompile(`GitHub returned|\bHTTP\b|\bstatus [1-5][0-9]{2}\b`)

// checkMustUnderstandDetail checks the detail of the first failure report of w for an
// entry whose must_understand the adapter cannot meet: the detail is the fix, then the
// pointer when there is one, as the contract's check writes it for the entry written as
// the fake sends it, that is with members added or replaced, and has no GitHub status or
// message, and no request reached GitHub.
func checkMustUnderstandDetail(t *testing.T, w *wired, name string, entry contracts.Change, members map[string]any) {
	t.Helper()
	detail := detailOf(w, 0)
	b, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	maps.Copy(doc, members)
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if want := contracts.CheckChangeMustUnderstand(b); want == nil || detail != want.Error() {
		t.Errorf("%s: detail %q, want the contract's %v", name, detail, want)
	}
	if gitHubText.MatchString(detail) {
		t.Errorf("%s: the detail has a GitHub status or message: %q", name, detail)
	}
	if len(w.gh.requests) != 0 {
		t.Errorf("%s: GitHub was asked %v", name, w.gh.requests)
	}
}

// TestAChangeRequestWithAPointerOfTheEntryItDoesNotDefineIsRefused lists a member of the
// entry that the contract does not define: the report is the contract's text, which
// starts with the fix, and the entry is not applied.
func TestAChangeRequestWithAPointerOfTheEntryItDoesNotDefineIsRefused(t *testing.T) {
	w := newChangeWired(t)
	entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
	entry.MustUnderstand = []string{"/target/extra"}
	w.apiary.add(entry)
	w.stepOK(t)
	want := `Use an adapter that defines "/target/extra"`
	if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || !strings.HasPrefix(detailOf(w, 0), want) {
		t.Errorf("reports %v, detail %q", r, detailOf(w, 0))
	}
	if len(w.gh.requests) != 0 || len(w.apiary.replies()) != 0 || !cursorIs(w, "c_1") {
		t.Errorf("GitHub was asked %v, replies %+v", w.gh.requests, w.apiary.replies())
	}
	checkMustUnderstandDetail(t, w, "/target/extra", entry, nil)
}

// TestAChangeRequestThatMustUnderstandHandedOverIsRefused lists /handed_over, which the
// contract defines and the adapter does not apply: the entry is reported refused with the
// contract's text for a member that the adapter does not define, and is not applied.
func TestAChangeRequestThatMustUnderstandHandedOverIsRefused(t *testing.T) {
	w := newChangeWired(t)
	entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
	entry.MustUnderstand = []string{"/handed_over"}
	w.apiary.add(entry)
	w.stepOK(t)
	if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) {
		t.Errorf("reports %v", r)
	}
	unknown := entry
	unknown.MustUnderstand = []string{"/zz"}
	b, err := json.Marshal(unknown)
	if err != nil {
		t.Fatal(err)
	}
	want := contracts.CheckChangeMustUnderstand(b)
	if want == nil || detailOf(w, 0) != strings.Replace(want.Error(), `"/zz"`, `"/handed_over"`, 1) {
		t.Errorf("detail %q, want the contract's text for /zz with /handed_over: %v", detailOf(w, 0), want)
	}
	if len(w.gh.requests) != 0 || len(w.apiary.replies()) != 0 || !cursorIs(w, "c_1") {
		t.Errorf("GitHub was asked %v, replies %+v", w.gh.requests, w.apiary.replies())
	}
}

// TestTheDetailOfARefusedPointerIsOneShortLine lists a pointer of 250 control characters,
// below data and not: the detail has at most 1000 characters, no control character and no
// line break.
func TestTheDetailOfARefusedPointerIsOneShortLine(t *testing.T) {
	for _, pointer := range []string{"/data/" + strings.Repeat("\x01", 240), "/" + strings.Repeat("\n", 250), "/data/" + strings.Repeat("ü", 240)} {
		w := newChangeWired(t)
		entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
		entry.MustUnderstand = []string{pointer}
		w.apiary.add(entry)
		w.stepOK(t)
		detail := detailOf(w, 0)
		if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || detail == "" || utf8.RuneCountInString(detail) > 1000 || strings.ContainsFunc(detail, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			t.Errorf("%.20q: reports %v, detail %q", pointer, r, detail)
		}
	}
}

// TestAPreviousWithOnlyAnUnknownMemberReadsAsEmpty has a change request whose previous is
// {"zz":1}: it has no title, so the entry opens a new draft with the entry's title.
func TestAPreviousWithOnlyAnUnknownMemberReadsAsEmpty(t *testing.T) {
	w := newChangeWired(t)
	entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
	w.apiary.add(entry)
	w.apiary.withMembers(0, map[string]any{"previous": map[string]any{"zz": 1}})
	w.stepOK(t)
	pulls := w.gh.pullRequests("acme/widgets")
	if len(pulls) != 1 || pulls[0].title != testTitle || !pulls[0].draft {
		t.Fatalf("pull requests %+v", pulls)
	}
	if d := w.apiary.draftsReplied()["acme/widgets"]; d == nil || d.Action != "created" || len(w.apiary.changeReports()) != 0 {
		t.Errorf("the reply %+v, reports %v", d, w.apiary.changeReports())
	}
}

// TestAPreviousWithAKnownAndAnUnknownMemberReadsTheKnownOne has an update whose previous
// is {"title":"<the title of the pull request>","zz":1}: the unknown member is ignored and
// the title is read, so the title of the pull request changes to the entry's title, as it
// does while it equals previous.title.
func TestAPreviousWithAKnownAndAnUnknownMemberReadsTheKnownOne(t *testing.T) {
	w := newChangeWired(t)
	w.apiary.add(changeOf(testChangeID, testTitle, "First text.", targetOf("acme/widgets", 1, openDraft)))
	w.stepOK(t)
	w.apiary.add(changeOf(testChangeID2, "Fix the widget well", "Second text.", targetOf("acme/widgets", 2, update(1))))
	w.apiary.withMembers(1, map[string]any{"previous": map[string]any{"title": testTitle, "zz": 1}})
	w.stepOK(t)
	pulls := w.gh.pullRequests("acme/widgets")
	if len(pulls) != 1 || pulls[0].title != "Fix the widget well" || !pulls[0].draft {
		t.Fatalf("pull requests %+v", pulls)
	}
	if d := w.apiary.draftsReplied()["acme/widgets"]; d == nil || d.Action != "updated" || d.Title != "Fix the widget well" || len(w.apiary.changeReports()) != 0 {
		t.Errorf("the reply %+v, reports %v", d, w.apiary.changeReports())
	}
}

// TestARefusalWithAnUnmetMustUnderstandHasNoCode gives signed 403 and 409 answers whose
// body is a refusal. A refusal with an unknown member that is not listed is read: its code
// reaches Answered, connection_ended ends the connection, and a 403 connection_unknown is
// lasting. A body that the adapter does not read has no code: one that lists a pointer it
// does not define, a must_understand that is no list or null, a space or a byte order
// mark before the object, data after the object, no JSON and an empty body. A 409 of it
// or a 403 of it ends nothing and may pass, see [sentAgain], so the request is sent
// again, and a 403 of it is not lasting, so it does not count toward the end of a
// connection. A 403 with a code, and a 400 or a 413 with or without one, are refusals for
// good.
func TestARefusalWithAnUnmetMustUnderstandHasNoCode(t *testing.T) {
	const ended, unknown = `"error":"connection_ended"`, `"error":"connection_unknown"`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"an unknown member", 409, `{` + ended + `,"zz":1}`, codeConnectionEnded},
		{"a listed member it defines", 409, `{` + ended + `,"must_understand":["/error"]}`, codeConnectionEnded},
		{"a listed member it does not define", 409, `{` + ended + `,"zz":1,"must_understand":["/zz"]}`, ""},
		{"a must_understand that is no list", 409, `{` + ended + `,"must_understand":"/error"}`, ""},
		{"a must_understand that is null", 409, `{` + ended + `,"must_understand":null}`, ""},
		{"a space before the object", 409, ` {` + ended + `}`, ""},
		{"a byte order mark before the object", 409, "\ufeff{" + ended + `}`, ""},
		{"data after the object", 409, `{` + ended + `}{}`, ""},
		{"no JSON", 409, `<html>`, ""},
		{"an empty body", 409, ``, ""},
		{"a 403 that is read", 403, `{` + unknown + `,"zz":1}`, codeConnectionUnknown},
		{"a 403 with a listed member it does not define", 403, `{` + unknown + `,"zz":1,"must_understand":["/zz"]}`, ""},
		{"a member of error in other case beside error", 409, `{"error":"connection_suspended","Error":"connection_ended"}`, codeConnectionSuspended},
		{"a member of error in other case alone", 409, `{"Error":"connection_ended"}`, ""},
		{"a 403 member of error in other case alone", 403, `{"Error":"connection_unknown"}`, ""},
		{"a 403 with a must_understand that is no list", 403, `{` + unknown + `,"must_understand":"/error"}`, ""},
		{"a 403 with a byte order mark before the object", 403, "\ufeff{" + unknown + `}`, ""},
		{"a 403 with no JSON", 403, `<html>`, ""},
		{"a 403 with an empty body", 403, ``, ""},
		{"a 403 with a code the contract defines", 403, `{"error":"forbidden","zz":1}`, codeForbidden},
		{"a 400 with no JSON", 400, `<html>`, ""},
		{"a 413 with no JSON", 413, `<html>`, ""},
		{"a 400 that is read", 400, `{"error":"invalid_request"}`, "invalid_request"},
	} {
		var endedBy, answered []string
		a := &Apiary{
			Ended:    func(connection string) { endedBy = append(endedBy, connection) },
			Answered: func(_ string, _ int, code string, _ time.Time) { answered = append(answered, code) },
		}
		err := a.judge("reading", &answer{status: tc.status, signed: true, body: []byte(tc.body)}, testConnection, testConnection)
		var refused *refusedError
		mayPass := tc.code == "" && (tc.status == 409 || tc.status == 403)
		if !errors.As(err, &refused) || refused.status != tc.status || refused.code != tc.code || IsPermanent(err) == mayPass || sentAgain(err) != (mayPass || tc.code == codeConnectionSuspended) {
			t.Errorf("%s: err %v", tc.name, err)
		}
		if want := tc.status == 409 && tc.code == codeConnectionEnded; (len(endedBy) == 1) != want {
			t.Errorf("%s: the connection ended %v, want %v", tc.name, endedBy, want)
		}
		if len(answered) != 1 || answered[0] != tc.code {
			t.Errorf("%s: Answered got %q, want %q", tc.name, answered, tc.code)
		}
		if tc.status == 403 && lasting(refused.code) != (tc.code == codeConnectionUnknown) {
			t.Errorf("%s: lasting(%q) is %v", tc.name, refused.code, lasting(refused.code))
		}
	}
}

// TestTheFeedReadsAPageWithMembersItDoesNotDefine reads pages as Qory Apiary may write
// them: a member of the answer and of an entry that the contract does not define is
// ignored; an entry of an unknown kind is read as its kind alone; a must_understand that
// is no list ends in an error for its entry alone; and an entry with no kind, or no
// object, or another member of the wrong type, is no feed.
func TestTheFeedReadsAPageWithMembersItDoesNotDefine(t *testing.T) {
	const head = `{"version":1,"revision":1,"cursor":"c_1",`
	page, err := checkChanges([]byte(head + `"more":true,"changes":[{"kind":"sync","interval":null,"x":1},{"kind":"label","status":["a"],"interval":"soon"},{"kind":"watch","work_item_id":"wi_1","url":"https://apiary.example.com/","must_understand":["/zz"]},{"kind":"sync","must_understand":["/interval"]}]}`))
	if err != nil || len(page.Changes) != 4 || len(page.unmet) != 4 {
		t.Fatalf("%+v %v", page, err)
	}
	if page.unmet[0] != nil || page.unmet[1] == nil || page.unmet[2] == nil || page.Changes[1].Kind != "label" || page.Changes[1].Status != "" || page.Changes[1].Interval != nil {
		t.Errorf("%+v", page)
	}
	if page.unmet[3] != nil || !slices.Equal(page.Changes[3].MustUnderstand, []string{"/interval"}) {
		t.Errorf("a list that the entry defines is lost: %+v", page.Changes[3])
	}
	// A must_understand that is no list belongs to its entry, whatever the kind: the page
	// is read, and the entry has the error of the contract's check.
	const fix = "set must_understand to a list of JSON Pointers, or leave it out"
	for _, value := range []string{`null`, `"/zz"`, `{"/zz":1}`, `5`, `["/zz",5]`} {
		for _, kind := range []string{`"kind":"sync"`, `"kind":"change_request","change_kind":"pull-request"`} {
			page, err := checkChanges([]byte(head + `"changes":[{` + kind + `,"must_understand":` + value + `}]}`))
			if err != nil || len(page.unmet) != 1 || page.unmet[0] == nil || !strings.HasPrefix(page.unmet[0].Error(), fix) {
				t.Errorf("%s %s: %+v %v", kind, value, page, err)
			}
		}
	}
	for _, body := range []string{`"changes":[{"status":"added"}]`, `"changes":[null]`, `"changes":["sync"]`, `"changes":[{"kind":"sync","interval":"soon"}]`, `"changes":[{"kind":"sync","interval":"soon","must_understand":"/zz"}]`} {
		if _, err := checkChanges([]byte(head + body + `}`)); err == nil || !strings.Contains(err.Error(), "not the feed's document") {
			t.Errorf("%s: err %v", body, err)
		}
	}
}

// TestAMustUnderstandThatIsNoListEndsInOneEntry reads a page whose sync entry has a string
// for must_understand, and whose change_request entry has an object: the sync entry is
// skipped and the change_request entry is reported refused with the fix first, the entry
// after them is applied, and the cursor moves past all three.
func TestAMustUnderstandThatIsNoListEndsInOneEntry(t *testing.T) {
	w := newChangeWired(t)
	w.apiary.add(syncEntry(1200), changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft)), syncEntry(1800))
	w.apiary.withMembers(0, map[string]any{"must_understand": "/interval"})
	w.apiary.withMembers(1, map[string]any{"must_understand": map[string]any{"/data": 1}})
	w.stepOK(t)
	if !intervalIs(w, "1800") || !cursorIs(w, "c_3") {
		t.Errorf("the interval is wrong, or the cursor is not at c_3")
	}
	if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || !strings.HasPrefix(detailOf(w, 0), "set must_understand to a list of JSON Pointers, or leave it out: ") {
		t.Errorf("reports %v, detail %q", r, detailOf(w, 0))
	}
	if len(w.gh.requests) != 0 || len(w.apiary.replies()) != 0 || strings.Count(w.log.String(), `"msg":"an entry of the change feed is skipped"`) != 1 {
		t.Errorf("GitHub was asked %v, replies %+v, log %s", w.gh.requests, w.apiary.replies(), w.log.String())
	}
}

// TestAChangeRequestWithAMalformedMustUnderstandIsRefused lists a pointer twice, 33
// pointers, and null: each entry is reported refused with the contract's text, which
// starts with the fix, and nothing is asked of GitHub.
func TestAChangeRequestWithAMalformedMustUnderstandIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		list    []string
		members map[string]any
		want    string
	}{
		{"a pointer twice", []string{"/title", "/text", "/title"}, nil, `list "/title" once in must_understand`},
		{"33 pointers", slices.Repeat([]string{"/title"}, contracts.MustUnderstandPointers+1), nil, "list at most 32 pointers in must_understand"},
		{"null", nil, map[string]any{"must_understand": nil}, "set must_understand to a list of JSON Pointers, or leave it out"},
	} {
		w := newChangeWired(t)
		entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
		entry.MustUnderstand = tc.list
		w.apiary.add(entry)
		if tc.members != nil {
			w.apiary.withMembers(0, tc.members)
		}
		w.stepOK(t)
		if r := w.apiary.changeReports(); !slices.Equal(r, []string{"acme/widgets refused"}) || !strings.HasPrefix(detailOf(w, 0), tc.want) {
			t.Errorf("%s: reports %v, detail %q", tc.name, r, detailOf(w, 0))
		}
		if len(w.gh.requests) != 0 || len(w.apiary.replies()) != 0 || !cursorIs(w, "c_1") {
			t.Errorf("%s: GitHub was asked %v, replies %+v", tc.name, w.gh.requests, w.apiary.replies())
		}
		checkMustUnderstandDetail(t, w, tc.name, entry, tc.members)
	}
}

// TestACommentWhoseMustUnderstandListsAPointerItDoesNotDefineIsSkipped has a comment
// entry, a known kind other than sync, and a work_item entry with a status serve does not
// know, each with an undefined pointer: both are skipped and acknowledged, nothing is
// posted or reported, and the page is not refused.
func TestACommentWhoseMustUnderstandListsAPointerItDoesNotDefineIsSkipped(t *testing.T) {
	w := newWired(t, filepath.Join(t.TempDir(), "state"))
	comment := commentEntry("acme/widgets", 7)
	comment.MustUnderstand = []string{"/zz"}
	shelved := contracts.Change{Kind: contracts.ChangeWorkItem, WorkItemID: "wi_42", Ref: itemOf("acme/widgets", 7), Status: "shelved", MustUnderstand: []string{"/zz"}}
	w.apiary.add(comment, shelved)
	w.stepOK(t)
	if !cursorIs(w, "c_2") || len(w.apiary.reports()) != 0 || len(w.apiary.changeReports()) != 0 || len(w.gh.requests) != 0 {
		t.Errorf("the cursor is not at c_2, or a report or a request was sent: %v %v", w.apiary.reports(), w.gh.requests)
	}
	logged := w.log.String()
	for _, kind := range []string{"comment", "work_item"} {
		if !strings.Contains(logged, `"msg":"an entry of the change feed is skipped","kind":"`+kind+`"`) {
			t.Errorf("the log has no skipped %s: %s", kind, logged)
		}
	}
}

// TestASkippedEntryStaysDoneWhenThePageIsReadAgain has a skipped sync entry before a
// comment entry whose post fails: the page is read twice, and the skipped entry is
// logged once and applies nothing.
func TestASkippedEntryStaysDoneWhenThePageIsReadAgain(t *testing.T) {
	w := newChangeWired(t)
	setGitHub(w.gh, func(f *fakeGitHub) { f.commentStatus, f.commentAnswer = 502, `{"message":"Bad Gateway"}` })
	skipped := syncEntry(900)
	skipped.MustUnderstand = []string{"/zz"}
	w.apiary.add(skipped, commentEntry("acme/widgets", 7))
	for range 2 {
		if err := w.feed.step(context.Background()); err == nil {
			t.Fatal("the comment fails, but the step passed")
		}
	}
	if n := strings.Count(w.log.String(), `"msg":"an entry of the change feed is skipped"`); n != 1 || !intervalIs(w, "") || !cursorIs(w, "") {
		t.Errorf("%d skipped lines, interval unset %v, cursor unset %v", n, intervalIs(w, ""), cursorIs(w, ""))
	}
}

// TestTheDetailOfACutPointerEndsWithTheCutMark lists a pointer below data of 106
// characters: the detail has its first 64 characters, then "...", closes the quote, and
// ends with the sentence of the refusal.
func TestTheDetailOfACutPointerEndsWithTheCutMark(t *testing.T) {
	w := newChangeWired(t)
	entry := changeOf(testChangeID, testTitle, "Text.", targetOf("acme/widgets", 2, openDraft))
	pointer := "/data/" + strings.Repeat("z", 100)
	entry.MustUnderstand = []string{pointer}
	w.apiary.add(entry)
	w.stepOK(t)
	want := github.FixUndefinedData + ` The entry lists "` + pointer[:maxLogged] + `...", which this adapter does not define.`
	if detail := detailOf(w, 0); detail != want {
		t.Errorf("detail %q, want %q", detail, want)
	}
}

// TestAnEntryWithAnUnknownStatusIsStillRefusedWhole checks that a work_item entry with a
// status serve does not know still stops its page, so the skip is for kinds alone.
func TestAnEntryWithAnUnknownStatusIsStillRefusedWhole(t *testing.T) {
	w := newWired(t, filepath.Join(t.TempDir(), "state"))
	w.apiary.add(contracts.Change{Kind: contracts.ChangeWorkItem, WorkItemID: "wi_42", Ref: itemOf("acme/widgets", 7), Status: "shelved", URL: "https://apiary.example.com/work-items/wi_42"})
	var u *unknownChange
	if err := w.feed.step(context.Background()); !errors.As(err, &u) || u.status != "shelved" {
		t.Errorf("err %v", err)
	}
}
