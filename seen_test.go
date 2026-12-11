package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// TestSeenChangeIsThePullRequestAsTheContractTakesIt checks each field of a change: the
// ref as GitHub shows it, the first line of the title without the characters a line
// stops, the head branch and then the commit subjects newest first, a text over 300
// characters or with U+0000 left out and never cut, and links and addresses each once.
func TestSeenChangeIsThePullRequestAsTheContractTakesIt(t *testing.T) {
	long := strings.Repeat("x", 301)
	messages := []string{"First commit\n\nbody", "Fix SHOP-12 on the order page\r\nmore", "", long, "Bad \x00 subject", "Newest commit"}
	closing := []string{"https://github.com/octo/app/issues/12", "https://github.com/octo/app/issues/12", "http://example.com/1"}
	ch, skip := seenChange(34, "https://github.com/octo/app/pull/34", "Delivery​ date\non the page", "See https://tracker.example.com/browse/SHOP-12.", "shop-12-delivery-date", messages, closing)
	if skip != "" {
		t.Fatalf("skipped: %s", skip)
	}
	want := contracts.SeenChange{
		Ref: "#34", URL: "https://github.com/octo/app/pull/34", ChangeKind: "pull-request", Title: "Delivery date",
		Links: []string{"https://github.com/octo/app/issues/12"},
		URLs:  []string{"https://tracker.example.com/browse/SHOP-12"},
		Texts: []string{"shop-12-delivery-date", "Newest commit", "Fix SHOP-12 on the order page", "First commit"},
		Body:  "See https://tracker.example.com/browse/SHOP-12.", BodyFormat: "markdown",
	}
	if got, _ := json.Marshal(ch); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("change\n got %s\nwant %s", got, must(json.Marshal(want)))
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// TestSeenChangeKeepsTheLimitsOfTheContract cuts a long title at 256 characters, keeps
// 64 texts, 32 links and 32 addresses, and skips a pull request whose title has no
// visible character.
func TestSeenChangeKeepsTheLimitsOfTheContract(t *testing.T) {
	var messages, closing []string
	var body strings.Builder
	for i := range 80 {
		messages = append(messages, fmt.Sprintf("Commit %d", i))
		closing = append(closing, fmt.Sprintf("https://github.com/octo/app/issues/%d", i))
		fmt.Fprintf(&body, "https://example.com/%d ", i)
	}
	ch, skip := seenChange(1, "https://github.com/octo/app/pull/1", strings.Repeat("é", 300), body.String(), "main", messages, closing)
	if skip != "" || len([]rune(ch.Title)) != 256 || len(ch.Texts) != 64 || len(ch.Links) != 32 || len(ch.URLs) != 32 {
		t.Errorf("skip %q, title %d, texts %d, links %d, urls %d", skip, len([]rune(ch.Title)), len(ch.Texts), len(ch.Links), len(ch.URLs))
	}
	if ch.Texts[1] != "Commit 79" || ch.Texts[63] != "Commit 17" {
		t.Errorf("texts %q ... %q, want the newest first", ch.Texts[1], ch.Texts[63])
	}
	if _, skip := seenChange(1, "https://github.com/octo/app/pull/1", " ‌ ", "", "main", nil, nil); skip == "" {
		t.Error("a title with no visible character is sent")
	}
}

// TestBodyURLsLeavesOutThePunctuationAroundAnAddress reads the addresses of a text as a
// person writes them: in a Markdown link, at the end of a sentence, in brackets.
func TestBodyURLsLeavesOutThePunctuationAroundAnAddress(t *testing.T) {
	for _, c := range []struct {
		body string
		want []string
	}{
		{"[ticket](https://tracker.example.com/browse/SHOP-12)", []string{"https://tracker.example.com/browse/SHOP-12"}},
		{"See https://example.com/a. And https://example.com/b, too!", []string{"https://example.com/a", "https://example.com/b"}},
		{"(see https://example.com/wiki/A_(b))", []string{"https://example.com/wiki/A_(b)"}},
		{"<https://example.com/x?y=1#z>", []string{"https://example.com/x?y=1#z"}},
		{"http://example.com/a and HTTPS://example.com/b and https:// alone", []string{}},
		{"https://example.com/é is not an address the contract takes; https://example.com/b» is", []string{"https://example.com/b"}},
		{"https://example.com/a https://example.com/a", []string{"https://example.com/a"}},
	} {
		if got := bodyURLs(c.body); !slices.Equal(got, c.want) {
			t.Errorf("%q: %q, want %q", c.body, got, c.want)
		}
	}
}

// fakeSeenAPI is GitHub's GraphQL for the reads of changes seen: the open pull requests
// of octo/app, whose id is 7, pages of [seenPerPage] after the cursor, which is the
// place in pulls, and one pull request by its number.
type fakeSeenAPI struct {
	mu    sync.Mutex
	pulls []map[string]any
	asked int
	// fail, when set, answers the page numbered fail 502.
	fail int
	// answers, when set, are the bodies of the first requests' 200s, in order.
	answers []string
	// onAsk, when set, is called with each request's number before it is answered.
	onAsk func(n int)
}

func (f *fakeSeenAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	var req struct {
		Query     string `json:"query"`
		Variables struct {
			Owner, Name string
			Number      int
			First       int
			After       *string
		} `json:"variables"`
	}
	b, _ := io.ReadAll(r.Body)
	if r.URL.Path != "/graphql" || json.Unmarshal(b, &req) != nil || req.Variables.Owner != "octo" || req.Variables.Name != "app" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if f.onAsk != nil {
		f.onAsk(f.asked)
	}
	if f.asked <= len(f.answers) {
		io.WriteString(w, f.answers[f.asked-1])
		return
	}
	if f.asked == f.fail {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"message":"Bad Gateway"}`)
		return
	}
	repo := map[string]any{"fullDatabaseId": "7"}
	if !strings.Contains(req.Query, "pullRequests(") {
		var found any
		for _, p := range f.pulls {
			if p["number"] == req.Variables.Number {
				found = p
			}
		}
		repo["pullRequest"] = found
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repo}})
		return
	}
	from := 0
	if req.Variables.After != nil {
		fmt.Sscan(*req.Variables.After, &from)
	}
	to := min(from+req.Variables.First, len(f.pulls))
	repo["pullRequests"] = map[string]any{
		"pageInfo": map[string]any{"hasNextPage": to < len(f.pulls), "endCursor": fmt.Sprint(to)},
		"nodes":    f.pulls[from:to],
	}
	json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repo}})
}

// seenPullJSON is the pull request number of octo/app as GraphQL answers it, open, by
// a person, with the title title.
func seenPullJSON(number int, title string) map[string]any {
	return map[string]any{
		"number": number, "url": fmt.Sprintf("https://github.com/octo/app/pull/%d", number), "title": title, "body": "", "createdAt": "2026-12-08T08:30:00Z",
		"state": "OPEN", "isDraft": false, "mergeable": "CONFLICTING", "merged": false,
		"headRefName": fmt.Sprintf("topic-%d", number), "headRefOid": headSHA, "baseRefName": "main",
		"headRepository":          map[string]any{"fullDatabaseId": "7"},
		"author":                  map[string]any{"login": "dana", "__typename": "User"},
		"closingIssuesReferences": map[string]any{"nodes": []any{}},
		"commits":                 map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"message": "Add it"}}}},
	}
}

// seenOn serves f and returns a [Watch] of octo/app on it, whose clock is at.
func seenOn(t *testing.T, f *fakeSeenAPI, at time.Time) Watch {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return Watch{Client: Client{API: srv.URL}, Pacer: &Pacer{Now: func() time.Time { return at }}, Token: WatchToken{InstallationToken: InstallationToken{Token: fakeToken}}, Repository: Repository{Owner: "octo", Name: "app"}}
}

// TestListSeenSendsTheOpenPullRequestsInPartsAndTheLastSaysComplete lists 30 open pull
// requests, two pages: two parts with the time of their page, the last complete, and
// every pull request in the open ones returned, with what the sweep reads of it.
func TestListSeenSendsTheOpenPullRequestsInPartsAndTheLastSaysComplete(t *testing.T) {
	f := &fakeSeenAPI{}
	for n := 1; n <= 30; n++ {
		f.pulls = append(f.pulls, seenPullJSON(n, fmt.Sprintf("Change %d", n)))
	}
	at := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	w := seenOn(t, f, at)
	var parts []contracts.ChangesSeen
	open, err := w.ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, pulls []SeenPull) error {
		if len(pulls) != len(req.Changes) {
			t.Errorf("%d pull requests for %d changes", len(pulls), len(req.Changes))
		}
		parts = append(parts, req)
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 || len(parts[0].Changes) != 25 || len(parts[1].Changes) != 5 || parts[0].Listing.Complete || !parts[1].Listing.Complete || parts[1].Listing.Part != 2 || parts[0].Listing.ID != parts[1].Listing.ID {
		t.Fatalf("parts %+v", parts)
	}
	if parts[0].Time != "2026-12-08T09:00:00Z" || parts[0].CollectionRef != "7" || parts[0].Changes[0].Ref != "#1" {
		t.Errorf("first part %+v", parts[0])
	}
	if p := open[30]; len(open) != 30 || p.State != "open" || p.Mergeable == nil || *p.Mergeable || p.HeadSHA != headSHA || p.BaseRef != "main" {
		t.Errorf("open %d, #30 %+v", len(open), p)
	}
}

// TestListSeenOfNoPullRequestSendsOneEmptyCompletePart and of one skipped sends no part
// that says complete.
func TestListSeenOfNoPullRequestSendsOneEmptyCompletePart(t *testing.T) {
	var parts []contracts.ChangesSeen
	send := func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
		parts = append(parts, req)
		return nil
	}
	w := seenOn(t, &fakeSeenAPI{}, time.Now())
	if _, err := w.ListSeen(context.Background(), 7, "qory", send, nil); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || len(parts[0].Changes) != 0 || !parts[0].Listing.Complete {
		t.Fatalf("parts %+v", parts)
	}
	parts = nil
	var skipped []int
	w = seenOn(t, &fakeSeenAPI{pulls: []map[string]any{seenPullJSON(1, "​"), seenPullJSON(2, "Two")}}, time.Now())
	open, err := w.ListSeen(context.Background(), 7, "qory", send, func(n int, _ string) { skipped = append(skipped, n) })
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || len(parts[0].Changes) != 1 || parts[0].Listing.Complete || !slices.Equal(skipped, []int{1}) || len(open) != 2 {
		t.Fatalf("parts %+v, skipped %v, open %d", parts, skipped, len(open))
	}
}

// TestListSeenSendsWritePathOfEachPullRequest lists a pull request of octo/app and one
// from a fork the token may not read: the first has its branch as write_path, the second
// none, each has its base branch as base_ref, and the listing is complete.
func TestListSeenSendsWritePathOfEachPullRequest(t *testing.T) {
	fork := seenPullJSON(2, "Two")
	fork["headRepository"] = nil
	page, _ := json.Marshal(map[string]any{
		"data": map[string]any{"repository": map[string]any{"fullDatabaseId": "7", "pullRequests": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": "2"},
			"nodes":    []any{seenPullJSON(1, "One"), fork},
		}}},
		"errors": []any{map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by integration", "path": []any{"repository", "pullRequests", "nodes", 1, "headRepository"}}},
	})
	var parts []contracts.ChangesSeen
	_, err := seenOn(t, &fakeSeenAPI{answers: []string{string(page)}}, time.Now()).ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
		parts = append(parts, req)
		return nil
	}, nil)
	if err != nil || len(parts) != 1 || !parts[0].Listing.Complete || len(parts[0].Changes) != 2 {
		t.Fatalf("err %v, parts %+v", err, parts)
	}
	if got := []string{parts[0].Changes[0].WritePath, parts[0].Changes[1].WritePath}; !slices.Equal(got, []string{"topic-1", ""}) {
		t.Errorf("write_path %q", got)
	}
	if got := []string{parts[0].Changes[0].BaseRef, parts[0].Changes[1].BaseRef}; !slices.Equal(got, []string{"main", "main"}) {
		t.Errorf("base_ref %q", got)
	}
}

// TestListSeenSkipsOnlyAPullRequestWhoseHeadRepositoryIdIsNotOne lists three pull
// requests, the second with a head repository's id that is not one: the other two are
// sent, the second is skipped, and the listing does not say it is complete.
func TestListSeenSkipsOnlyAPullRequestWhoseHeadRepositoryIdIsNotOne(t *testing.T) {
	bad := seenPullJSON(2, "Two")
	bad["headRepository"] = map[string]any{"fullDatabaseId": "seven"}
	f := &fakeSeenAPI{pulls: []map[string]any{seenPullJSON(1, "One"), bad, seenPullJSON(3, "Three")}}
	var parts []contracts.ChangesSeen
	var skipped []int
	open, err := seenOn(t, f, time.Now()).ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
		parts = append(parts, req)
		return nil
	}, func(n int, _ string) { skipped = append(skipped, n) })
	if err != nil || len(parts) != 1 || parts[0].Listing.Complete || len(parts[0].Changes) != 2 || !slices.Equal(skipped, []int{2}) || len(open) != 3 {
		t.Fatalf("err %v, parts %+v, skipped %v, open %d", err, parts, skipped, len(open))
	}
	if parts[0].Changes[0].Ref != "#1" || parts[0].Changes[1].Ref != "#3" {
		t.Errorf("changes %+v", parts[0].Changes)
	}
}

// TestListSeenThatFailsSaysNoPartComplete keeps the first part and returns the error of
// the second page.
func TestListSeenThatFailsSaysNoPartComplete(t *testing.T) {
	f := &fakeSeenAPI{fail: 2}
	for n := 1; n <= 30; n++ {
		f.pulls = append(f.pulls, seenPullJSON(n, "Change"))
	}
	var parts []contracts.ChangesSeen
	_, err := seenOn(t, f, time.Now()).ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
		parts = append(parts, req)
		return nil
	}, nil)
	if err == nil || len(parts) != 1 || parts[0].Listing.Complete {
		t.Fatalf("err %v, parts %+v", err, parts)
	}
}

// TestSeenPullReadsOnePullRequestAndWhoOpenedIt reads a pull request of the App's bot
// from a fork, and a pull request GitHub does not have as its 404.
func TestSeenPullReadsOnePullRequestAndWhoOpenedIt(t *testing.T) {
	p := seenPullJSON(5, "Five")
	p["author"] = map[string]any{"login": "qory", "__typename": "Bot"}
	p["headRepository"] = map[string]any{"fullDatabaseId": "9"}
	w := seenOn(t, &fakeSeenAPI{pulls: []map[string]any{p}}, time.Now())
	got, err := w.SeenPull(context.Background(), 7, 5, "qory")
	if err != nil {
		t.Fatal(err)
	}
	if !got.ByApp || !got.Fork || got.Change.Ref != "#5" || got.Change.WritePath != "" || got.Pull.Number != 5 {
		t.Errorf("%+v", got)
	}
	p["author"] = map[string]any{"login": "qory[bot]", "__typename": "Bot"}
	if got, err := w.SeenPull(context.Background(), 7, 5, "qory"); err != nil || !got.ByApp {
		t.Errorf("the App's bot with the suffix: err %v, %+v", err, got)
	}
	if got, _ := w.SeenPull(context.Background(), 7, 5, "other"); got.ByApp {
		t.Error("another App's pull request is taken as this App's")
	}
	if _, err := w.SeenPull(context.Background(), 7, 6, "qory"); !Gone(err) {
		t.Errorf("a missing pull request: %v", err)
	}
	if _, err := w.SeenPull(context.Background(), 8, 5, "qory"); err == nil {
		t.Error("a repository with another id is read")
	}
}

// TestSeenPullSendsTheHeadBranchAsWritePathInTheSameRepository sends write_path only
// when GitHub returns the head repository with the pull request's repository's id and
// the branch fits the contract; a fork, a head repository GitHub returns as null, or
// one the token may not read (FORBIDDEN or NOT_FOUND) sends none. Another error there
// fails the read, and an id that is not one skips the pull request. Each body sent fits
// the schema of POST /v1/changes-seen.
func TestSeenPullSendsTheHeadBranchAsWritePathInTheSameRepository(t *testing.T) {
	schema, err := contracts.CompileClosed("changes-seen.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("b", 255)
	for _, c := range []struct {
		name    string
		head    any
		branch  string
		errs    []any
		want    string
		fork    bool
		fails   bool
		skipped bool
	}{
		{name: "same repository", head: map[string]any{"fullDatabaseId": "7"}, branch: "topic-5", want: "topic-5"},
		{name: "255 characters", head: map[string]any{"fullDatabaseId": "7"}, branch: long, want: long},
		{name: "joiner U+200D", head: map[string]any{"fullDatabaseId": "7"}, branch: "a‍b", want: "a‍b"},
		{name: "256 characters", head: map[string]any{"fullDatabaseId": "7"}, branch: long + "b"},
		{name: "format character U+200B", head: map[string]any{"fullDatabaseId": "7"}, branch: "a​b"},
		{name: "control character U+0085", head: map[string]any{"fullDatabaseId": "7"}, branch: "ab"},
		{name: "fork with the same branch name", head: map[string]any{"fullDatabaseId": "9"}, branch: "topic-5", fork: true},
		{name: "head repository null", head: nil, branch: "topic-5", fork: true},
		{name: "head repository's id null", head: map[string]any{"fullDatabaseId": nil}, branch: "topic-5", fork: true},
		{name: "head repository not readable", head: nil, branch: "topic-5", fork: true,
			errs: []any{map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by integration", "path": []any{"repository", "pullRequest", "headRepository"}}}},
		{name: "head repository not found", head: nil, branch: "topic-5", fork: true,
			errs: []any{map[string]any{"type": "NOT_FOUND", "message": "Could not resolve to a Repository.", "path": []any{"repository", "pullRequest", "headRepository"}}}},
		{name: "another error at the head repository", head: nil, branch: "topic-5", fails: true,
			errs: []any{map[string]any{"type": "INTERNAL", "message": "Something went wrong", "path": []any{"repository", "pullRequest", "headRepository"}}}},
		{name: "head repository's id not one", head: map[string]any{"fullDatabaseId": 7}, branch: "topic-5", fork: true, skipped: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := seenPullJSON(5, "Five")
			p["headRepository"], p["headRefName"] = c.head, c.branch
			answer := map[string]any{"data": map[string]any{"repository": map[string]any{"fullDatabaseId": "7", "pullRequest": p}}}
			if c.errs != nil {
				answer["errors"] = c.errs
			}
			b, _ := json.Marshal(answer)
			got, err := seenOn(t, &fakeSeenAPI{answers: []string{string(b)}}, time.Now()).SeenPull(context.Background(), 7, 5, "qory")
			if c.fails {
				if err == nil {
					t.Fatalf("read: %+v", got.Change)
				}
				return
			}
			if err != nil || (got.Skip != "") != c.skipped {
				t.Fatalf("err %v, skip %q", err, got.Skip)
			}
			if got.Change.WritePath != c.want || got.Fork != c.fork {
				t.Errorf("write_path %q, fork %v; want %q, %v", got.Change.WritePath, got.Fork, c.want, c.fork)
			}
			body, _ := json.Marshal(contracts.ChangesSeen{Version: contracts.Version, Time: "2026-12-08T09:00:00Z", CollectionRef: "7", Changes: []contracts.SeenChange{got.Change}})
			doc, _ := jsonschema.UnmarshalJSON(strings.NewReader(string(body)))
			if err := schema.Validate(doc); err != nil {
				t.Errorf("the body breaks the schema: %v", err)
			}
		})
	}
}

// TestSeenPullSendsTheBaseBranchAsBaseRef sends the branch that the pull request targets
// as base_ref, from a fork too, when the branch fits the contract, and leaves it out,
// never cut, when it does not, with write_path too, so no run writes to the pull request.
// Each body sent fits the schema of POST /v1/changes-seen.
func TestSeenPullSendsTheBaseBranchAsBaseRef(t *testing.T) {
	schema, err := contracts.CompileClosed("changes-seen.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 255)
	for _, c := range []struct {
		name, base, want, writePath string
		head                        string
	}{
		{name: "main", base: "main", want: "main", writePath: "topic-5"},
		{name: "a branch with a slash", base: "release/2", want: "release/2", writePath: "topic-5"},
		{name: "255 characters", base: long, want: long, writePath: "topic-5"},
		{name: "joiner U+200D", base: "a\u200db", want: "a\u200db", writePath: "topic-5"},
		{name: "non-joiner U+200C", base: "a\u200cb", want: "a\u200cb", writePath: "topic-5"},
		{name: "from a fork", base: "main", want: "main", head: "9"},
		{name: "256 characters", base: long + "é"},
		{name: "format character U+200B", base: "a\u200bb"},
		{name: "control character U+0085", base: "a\u0085b"},
		{name: "line separator U+2028", base: "a\u2028b"},
		{name: "paragraph separator U+2029", base: "a\u2029b"},
		{name: "line feed", base: "release\n2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := seenPullJSON(5, "Five")
			p["baseRefName"] = c.base
			if c.head != "" {
				p["headRepository"] = map[string]any{"fullDatabaseId": c.head}
			}
			got, err := seenOn(t, &fakeSeenAPI{pulls: []map[string]any{p}}, time.Now()).SeenPull(context.Background(), 7, 5, "qory")
			if err != nil || got.Skip != "" {
				t.Fatalf("err %v, skip %q", err, got.Skip)
			}
			if got.Change.BaseRef != c.want || got.Change.WritePath != c.writePath || got.Pull.BaseRef != c.base {
				t.Errorf("base_ref %q, write_path %q, base %q; want %q, %q, %q", got.Change.BaseRef, got.Change.WritePath, got.Pull.BaseRef, c.want, c.writePath, c.base)
			}
			body, _ := json.Marshal(contracts.ChangesSeen{Version: contracts.Version, Time: "2026-12-08T09:00:00Z", CollectionRef: "7", Changes: []contracts.SeenChange{got.Change}})
			if strings.Contains(string(body), `"base_ref"`) != (c.want != "") {
				t.Errorf("body %s", body)
			}
			doc, _ := jsonschema.UnmarshalJSON(strings.NewReader(string(body)))
			if err := schema.Validate(doc); err != nil {
				t.Errorf("the body breaks the schema: %v", err)
			}
		})
	}
}

// checkSeen fails when the body req breaks the schema of POST /v1/changes-seen or is
// larger than a request may be.
func checkSeen(t *testing.T, req contracts.ChangesSeen) {
	t.Helper()
	schema, err := contracts.CompileClosed("changes-seen.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > contracts.MaxRequest {
		t.Errorf("the body has %d bytes", len(body))
	}
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Errorf("the body breaks the schema: %v", err)
	}
}

// TestSeenPullSendsTheAuthorTimeAndBody reads one pull request and a listing of it: both
// send its author, time and text fitted to the contract, and leave out what GitHub does
// not return or the contract does not take.
func TestSeenPullSendsTheAuthorTimeAndBody(t *testing.T) {
	user := func(login string) any { return map[string]any{"login": login, "__typename": "User"} }
	const created = "2026-12-08T08:30:00Z"
	for _, c := range []struct {
		name                          string
		author, createdAt, body       any
		wantAuthor, wantTime, wantTxt string
	}{
		{name: "all", author: user("dana"), createdAt: created, body: "Closes #12.\r\n\n<b>é</b>", wantAuthor: "dana", wantTime: created, wantTxt: "Closes #12.\r\n\n<b>é</b>"},
		{name: "a bot", author: map[string]any{"login": "example-bot", "__typename": "Bot"}, createdAt: created, body: "Text", wantAuthor: "example-bot[bot]", wantTime: created, wantTxt: "Text"},
		{name: "a bot with the suffix", author: map[string]any{"login": "example-bot[bot]", "__typename": "Bot"}, createdAt: created, body: "Text", wantAuthor: "example-bot[bot]", wantTime: created, wantTxt: "Text"},
		{name: "no author and no text", createdAt: created, body: "", wantTime: created},
		{name: "nothing visible", author: user("\u200b \u200d"), createdAt: created, body: "\x00\x00", wantTime: created},
		{name: "an email address", author: user("dana@example.com"), createdAt: created, body: nil, wantTime: created},
		{name: "no time", author: user("dana"), createdAt: nil, body: "Text", wantAuthor: "dana", wantTxt: "Text"},
		{name: "not a time", author: user("dana"), createdAt: "yesterday", body: "Text", wantAuthor: "dana", wantTxt: "Text"},
		{name: "a time with an offset and a fraction", author: user("dana"), createdAt: "2026-12-08T10:30:00.75+02:00", body: "Text", wantAuthor: "dana", wantTime: created, wantTxt: "Text"},
		{name: "over the limits", author: user(strings.Repeat("é", 101)), createdAt: created, body: strings.Repeat("\U0001F600", 65537), wantAuthor: strings.Repeat("é", 100), wantTime: created, wantTxt: strings.Repeat("\U0001F600", 65536)},
		{name: "refused characters", author: user("da\x00na\u202e\n"), createdAt: created, body: "\x00a\x00b\x01\u2028", wantAuthor: "dana", wantTime: created, wantTxt: "ab\x01\u2028"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := seenPullJSON(5, "Five")
			p["author"], p["createdAt"], p["body"] = c.author, c.createdAt, c.body
			w := seenOn(t, &fakeSeenAPI{pulls: []map[string]any{p}}, time.Now())
			got, err := w.SeenPull(context.Background(), 7, 5, "qory")
			if err != nil || got.Skip != "" {
				t.Fatalf("err %v, skip %q", err, got.Skip)
			}
			changes := []contracts.SeenChange{got.Change}
			checkSeen(t, contracts.ChangesSeen{Version: contracts.Version, Time: created, CollectionRef: "7", Changes: changes})
			if _, err := w.ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
				checkSeen(t, req)
				changes = append(changes, req.Changes...)
				return nil
			}, nil); err != nil || len(changes) != 2 {
				t.Fatalf("err %v, %d changes", err, len(changes))
			}
			format := ""
			if c.wantTxt != "" {
				format = "markdown"
			}
			for _, ch := range changes {
				if ch.AuthorName != c.wantAuthor || ch.CreatedAt != c.wantTime || ch.Body != c.wantTxt || ch.BodyFormat != format {
					t.Errorf("author %q, time %q, text of %d bytes, format %q", ch.AuthorName, ch.CreatedAt, len(ch.Body), ch.BodyFormat)
				}
			}
		})
	}
}

// TestListSeenSplitsLargeBodies lists 26 pull requests whose text is at the contract's
// limit and 6 bytes a character in JSON: each part fits a request, every pull request is
// sent with its whole text, and the last part alone says complete.
func TestListSeenSplitsLargeBodies(t *testing.T) {
	text := strings.Repeat("\x01", 65536)
	f := &fakeSeenAPI{}
	for n := 1; n <= 26; n++ {
		p := seenPullJSON(n, "Change")
		p["body"] = text
		f.pulls = append(f.pulls, p)
	}
	var parts []contracts.ChangesSeen
	var refs []string
	if _, err := seenOn(t, f, time.Now()).ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
		checkSeen(t, req)
		parts = append(parts, req)
		for _, ch := range req.Changes {
			refs = append(refs, ch.Ref)
			if ch.Body != text {
				t.Errorf("%s has a text of %d bytes", ch.Ref, len(ch.Body))
			}
		}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	// 25 on the first page, two to a part, and one on the second.
	if len(parts) != 14 || len(refs) != 26 || refs[25] != "#26" {
		t.Errorf("%d parts of %q", len(parts), refs)
	}
	for i, p := range parts {
		if p.Listing.Part != i+1 || p.Listing.Complete != (i == len(parts)-1) {
			t.Errorf("part %d: %+v", i+1, p.Listing)
		}
	}
}

// TestAPullRequestAtEveryLimitFitsARequest lists a pull request with each member at the
// contract's limit and each character escaped in JSON: it keeps its text with addresses
// of issues as long as GitHub's, and is sent without it when they make the request
// larger than 1 MiB.
func TestAPullRequestAtEveryLimitFitsARequest(t *testing.T) {
	address := func(i int, n int) string {
		u := fmt.Sprintf("https://example.com/%02d?", i)
		return u + strings.Repeat("&", n-len(u))
	}
	for _, c := range []struct {
		name string
		link int
		want bool
	}{
		{"GitHub's addresses", 200, true},
		// The change with its text is under 1 MiB, and the request around it is over.
		{"addresses that leave no room for the envelope", 730, false},
		{"the longest addresses", 2048, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var urls strings.Builder
			var links, commits []any
			for i := range 32 {
				urls.WriteString(address(i, 2048) + "\x01")
				links = append(links, map[string]any{"url": address(i, c.link)})
			}
			for range 64 {
				commits = append(commits, map[string]any{"commit": map[string]any{"message": strings.Repeat("\x01", 300)}})
			}
			p := seenPullJSON(5, strings.Repeat("&", 256))
			p["url"], p["headRefName"], p["baseRefName"] = address(0, 2048), strings.Repeat("&", 255), strings.Repeat("&", 255)
			p["author"] = map[string]any{"login": strings.Repeat("&", 100)}
			p["body"] = urls.String()
			p["closingIssuesReferences"], p["commits"] = map[string]any{"nodes": links}, map[string]any{"nodes": commits}
			sent := 0
			if _, err := seenOn(t, &fakeSeenAPI{pulls: []map[string]any{p}}, time.Now()).ListSeen(context.Background(), 7, "qory", func(_ context.Context, req contracts.ChangesSeen, _ []SeenPull) error {
				sent++
				checkSeen(t, req)
				ch := req.Changes[0]
				if len(ch.Links) != 32 || len(ch.URLs) != 32 || len(ch.Texts) != 64 || (ch.Body != "") != c.want || (ch.BodyFormat != "") != c.want {
					t.Errorf("%d links, %d addresses, %d texts, a text of %d bytes, format %q", len(ch.Links), len(ch.URLs), len(ch.Texts), len(ch.Body), ch.BodyFormat)
				}
				return nil
			}, nil); err != nil || sent != 1 {
				t.Errorf("err %v, %d parts", err, sent)
			}
		})
	}
}

// seenClock is a test clock that a [Pacer] sleeps on: each sleep moves it on.
type seenClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *seenClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *seenClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// seenOnClock is [seenOn] with the clock c, which the Pacer's sleeps move on.
func seenOnClock(t *testing.T, f *fakeSeenAPI, c *seenClock) Watch {
	t.Helper()
	w := seenOn(t, f, time.Time{})
	w.Pacer = &Pacer{Now: c.now, Sleep: func(_ context.Context, d time.Duration) error { c.add(d); return nil }}
	return w
}

// TestSeenPullAfterARateLimitReadsTheNextAnswerAlone has GraphQL answer its rate limit,
// then the pull request: the read waits, and the second answer is read without the
// first's errors, so it is not taken as rate limited again.
func TestSeenPullAfterARateLimitReadsTheNextAnswerAlone(t *testing.T) {
	c := &seenClock{t: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)}
	f := &fakeSeenAPI{pulls: []map[string]any{seenPullJSON(5, "Five")}, answers: []string{`{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`}}
	got, err := seenOnClock(t, f, c).SeenPull(context.Background(), 7, 5, "qory")
	if err != nil || got.Pull.Number != 5 || f.asked != 2 {
		t.Fatalf("%+v, %v, asked %d", got, err, f.asked)
	}
}

// TestSeenPullReadsGraphQLsErrors leaves out the links of a FORBIDDEN under
// closingIssuesReferences, fails on another error there, reads NOT_FOUND at
// pullRequest as GitHub's 404, and fails on any other error.
func TestSeenPullReadsGraphQLsErrors(t *testing.T) {
	p := seenPullJSON(5, "Five")
	p["closingIssuesReferences"] = map[string]any{"nodes": []any{nil}}
	node, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": map[string]any{"fullDatabaseId": "7", "pullRequest": p}}, "errors": []any{map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by integration", "path": []any{"repository", "pullRequest", "closingIssuesReferences", "nodes", 0}}}})
	w := seenOn(t, &fakeSeenAPI{answers: []string{string(node)}}, time.Now())
	if got, err := w.SeenPull(context.Background(), 7, 5, "qory"); err != nil || len(got.Change.Links) != 0 {
		t.Errorf("an error under closingIssuesReferences: %+v, %v", got.Change, err)
	}
	w = seenOn(t, &fakeSeenAPI{answers: []string{`{"data":{"repository":{"fullDatabaseId":"7","pullRequest":null}},"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a PullRequest with the number of 5.","path":["repository","pullRequest"]}]}`}}, time.Now())
	if _, err := w.SeenPull(context.Background(), 7, 5, "qory"); !Gone(err) {
		t.Errorf("NOT_FOUND at pullRequest: %v", err)
	}
	other, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": map[string]any{"fullDatabaseId": "7", "pullRequest": p}}, "errors": []any{map[string]any{"type": "INTERNAL", "message": "Something went wrong", "path": []any{"repository", "pullRequest", "closingIssuesReferences"}}}})
	w = seenOn(t, &fakeSeenAPI{answers: []string{string(other)}}, time.Now())
	if _, err := w.SeenPull(context.Background(), 7, 5, "qory"); err == nil {
		t.Error("another error under closingIssuesReferences leaves the links out")
	}
	w = seenOn(t, &fakeSeenAPI{answers: []string{`{"data":{"repository":{"fullDatabaseId":"7","pullRequest":null}},"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration","path":["repository","pullRequest"]}]}`}}, time.Now())
	if _, err := w.SeenPull(context.Background(), 7, 5, "qory"); err == nil || Gone(err) || strings.Contains(err.Error(), fakeToken) {
		t.Errorf("another error: %v", err)
	}
}

// TestASlowReadForChangesSeenIsMadeAgain has the first read of a pull request take 3
// minutes and the second 1: the time sent is the second's. A listing whose every read
// of a page is slow fails and sends nothing.
func TestASlowReadForChangesSeenIsMadeAgain(t *testing.T) {
	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	c := &seenClock{t: start}
	f := &fakeSeenAPI{pulls: []map[string]any{seenPullJSON(5, "Five")}}
	f.onAsk = func(n int) { c.add(map[bool]time.Duration{true: 3 * time.Minute, false: time.Minute}[n == 1]) }
	got, err := seenOnClock(t, f, c).SeenPull(context.Background(), 7, 5, "qory")
	if err != nil || f.asked != 2 || !got.At.Equal(start.Add(3*time.Minute)) {
		t.Fatalf("%v, asked %d, at %s", err, f.asked, got.At)
	}
	f = &fakeSeenAPI{pulls: []map[string]any{seenPullJSON(5, "Five")}}
	f.onAsk = func(int) { c.add(3 * time.Minute) }
	sent := 0
	_, err = seenOnClock(t, f, c).ListSeen(context.Background(), 7, "qory", func(context.Context, contracts.ChangesSeen, []SeenPull) error { sent++; return nil }, nil)
	if err == nil || sent != 0 || f.asked != seenTries {
		t.Fatalf("%v, sent %d, asked %d", err, sent, f.asked)
	}
}
