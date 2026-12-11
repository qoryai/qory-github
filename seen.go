package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/qoryai/integrations/contracts"
)

// seenPerPage is how many pull requests a page of [Watch.ListSeen] has. A page reads
// each pull request's text, its 64 newest commit messages and 32 closing issues, so it
// is kept well below GraphQL's 100 to keep an answer small.
const seenPerPage = 25

// seenFresh is how long a read for changes seen may take, from the time taken before
// it, which the request sends, and seenTries how many times a slower read is made
// again. Qory Apiary refuses a time more than 300 seconds from its clock, and a read
// may wait for GitHub's rate limit, see [Pacer].
const (
	seenFresh = 2 * time.Minute
	seenTries = 3
)

// seenEnvelope is more bytes than a request for changes seen has around its changes.
const seenEnvelope = 1024

// seenFields are what the reads for changes seen ask GraphQL of a pull request: what
// [SeenChange] sends, and what [PullRead] has. commits(last: 64) are its 64 newest
// commits, oldest first; their message is read whole, since a subject is never cut,
// see [SeenChange]. headRepository is the repository of the head branch, null when
// GitHub has none, as for a deleted fork, or the token cannot read it.
const seenFields = `fragment seen on PullRequest {
  number url title body createdAt state isDraft mergeable merged
  headRefName headRefOid baseRefName
  headRepository { fullDatabaseId }
  mergeCommit { oid }
  author { login __typename }
  closingIssuesReferences(first: 32) { nodes { url } }
  commits(last: 64) { nodes { commit { message } } }
}`

// seenPullQuery reads one pull request of a repository, and the repository's id.
const seenPullQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    fullDatabaseId
    pullRequest(number: $number) { ...seen }
  }
}
` + seenFields

// seenListQuery reads one page of a repository's open pull requests, oldest first, the
// page after the cursor $after, or the first page when it is null, and the
// repository's id.
const seenListQuery = `query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    fullDatabaseId
    pullRequests(states: OPEN, first: $first, after: $after, orderBy: {field: CREATED_AT, direction: ASC}) {
      pageInfo { hasNextPage endCursor }
      nodes { ...seen }
    }
  }
}
` + seenFields

// gqlSeenPull is a pull request as [seenFields] reads it.
type gqlSeenPull struct {
	Number         int    `json:"number"`
	URL            string `json:"url"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	CreatedAt      string `json:"createdAt"`
	State          string `json:"state"`
	IsDraft        bool   `json:"isDraft"`
	Mergeable      string `json:"mergeable"`
	Merged         bool   `json:"merged"`
	HeadRefName    string `json:"headRefName"`
	HeadRefOid     string `json:"headRefOid"`
	BaseRefName    string `json:"baseRefName"`
	HeadRepository *struct {
		FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
	} `json:"headRepository"`
	MergeCommit *gqlOID `json:"mergeCommit"`
	Author      *struct {
		Login    string `json:"login"`
		Typename string `json:"__typename"`
	} `json:"author"`
	ClosingIssuesReferences *struct {
		Nodes []*struct {
			URL string `json:"url"`
		} `json:"nodes"`
	} `json:"closingIssuesReferences"`
	Commits struct {
		Nodes []*struct {
			Commit *struct {
				Message string `json:"message"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type gqlOID struct {
	OID string `json:"oid"`
}

// SeenPull is a pull request as the reads for changes seen return it.
type SeenPull struct {
	// Pull is the pull request as [Watch.Pull] reads it.
	Pull PullRead
	// Change is the pull request as POST /v1/changes-seen sends it, see [seenChange].
	Change contracts.SeenChange
	// Skip is why Change cannot be sent, as Qory Apiary would refuse it, such as a title
	// with no visible character; empty, Change is sent.
	Skip string
	// Fork is whether the head branch is in a repository other than the pull request's,
	// by the repositories' ids, or in one GitHub does not return, see [seenPullOf].
	Fork bool
	// ByApp is whether the App's bot opened the pull request, as for a change_request
	// entry of the change feed.
	ByApp bool
	// At is the time taken before the read, which POST /v1/changes-seen sends; set by
	// [Watch.SeenPull] alone.
	At time.Time
}

// SeenPull reads the pull request number of the repository whose id is repository, by
// GraphQL, for changes seen: one request. slug is the App's, whose bot's pull requests
// are [SeenPull.ByApp]. A pull request GraphQL does not find is GitHub's 404, which
// [Gone] reads. A read slower than [seenFresh] is made again, see [Watch.freshRead].
func (w Watch) SeenPull(ctx context.Context, repository int64, number int, slug string) (SeenPull, error) {
	const what = "reading the pull request for changes seen"
	if number <= 0 {
		return SeenPull{}, errors.New(what + ": the number is not one")
	}
	var got struct {
		Data struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *gqlSeenPull    `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []gqlError `json:"errors"`
	}
	at, err := w.freshRead(what, func() error {
		return w.graphql(ctx, what, seenPullQuery, map[string]any{"number": number}, &got, func() []gqlError { return got.Errors })
	})
	if err != nil {
		return SeenPull{}, err
	}
	r := got.Data.Repository
	if r == nil {
		return SeenPull{}, fmt.Errorf("%s: GitHub answers no repository by that name", what)
	}
	if id, ok := fullDatabaseID(r.FullDatabaseID); !ok || id != repository {
		return SeenPull{}, fmt.Errorf("%s: GitHub answers a repository whose id is not %d, or no id", what, repository)
	}
	if r.PullRequest == nil {
		return SeenPull{}, &answerError{what: what, status: http.StatusNotFound, message: "GitHub answers no pull request with that number"}
	}
	p, err := seenPullOf(*r.PullRequest, repository, slug)
	if err != nil || p.Pull.Number != number {
		return SeenPull{}, fmt.Errorf("%s: %s", what, orAnother(err))
	}
	p.At = at
	return p, nil
}

// freshRead makes the read read, and makes it again while it takes longer than
// [seenFresh], [seenTries] times at most. It returns the time taken before the read
// that was fast enough.
func (w Watch) freshRead(what string, read func() error) (time.Time, error) {
	p := w.Pacer
	if p == nil {
		p = &Pacer{}
	}
	for range seenTries {
		at := p.now()
		if err := read(); err != nil {
			return time.Time{}, err
		}
		if p.now().Sub(at) <= seenFresh {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("%s: each of %d reads took longer than %s, too long for Qory Apiary to take the read's time", what, seenTries, seenFresh)
}

// orAnother is err's text, or that GitHub answered another pull request.
func orAnother(err error) string {
	if err != nil {
		return err.Error()
	}
	return "GitHub answers another pull request"
}

// ListSeen lists the repository's open pull requests by GraphQL's cursor, oldest first,
// [seenPerPage] to a page, and sends them as the parts of one listing of POST
// /v1/changes-seen with send, which gets each part and the pull requests in it. The
// repository is the one whose id is repository, by Watch's owner/name; slug is the
// App's, see [SeenPull.ByApp]. It returns every open pull request read, by number, the
// skipped ones too, once the listing is read and sent in full.
//
// A part has at most 100 changes and 1 MiB, and only changes of one page, so its time,
// taken before that page's request, is never later than the read of its changes; a
// page read slower than [seenFresh] is read again, see [Watch.freshRead]. The
// last part says the listing is complete, since paging by cursor skips no pull
// request, unless a pull request was skipped, see [SeenPull.Skip], each of which skip
// gets. A repository with no open pull request sends one part with no changes that says
// it is complete. A listing that fails stops: the parts sent stay, none says it is
// complete, and the error is returned.
func (w Watch) ListSeen(ctx context.Context, repository int64, slug string, send func(context.Context, contracts.ChangesSeen, []SeenPull) error, skip func(number int, why string)) (map[int]PullRead, error) {
	const what = "listing the open pull requests for changes seen"
	p := w.Pacer
	if p == nil {
		p = &Pacer{}
		w.Pacer = p
	}
	listing := contracts.Listing{ID: randomHex(), StartedAt: contracts.FormatTime(p.now())}
	open := map[int]PullRead{}
	skipped := false
	var after string
	cursors := map[string]bool{}
	for page := 1; ; page++ {
		if page > maxIssuePages {
			return nil, fmt.Errorf("%s: GitHub has more than %d pages, which a listing never reads", what, maxIssuePages)
		}
		vars := map[string]any{"first": seenPerPage, "after": nil}
		if after != "" {
			vars["after"] = after
		}
		var got struct {
			Data struct {
				Repository *struct {
					FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
					PullRequests   struct {
						PageInfo struct {
							HasNextPage bool    `json:"hasNextPage"`
							EndCursor   *string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []*gqlSeenPull `json:"nodes"`
					} `json:"pullRequests"`
				} `json:"repository"`
			} `json:"data"`
			Errors []gqlError `json:"errors"`
		}
		readAt, err := w.freshRead(what, func() error {
			return w.graphql(ctx, what, seenListQuery, vars, &got, func() []gqlError { return got.Errors })
		})
		if err != nil {
			return nil, err
		}
		at := contracts.FormatTime(readAt)
		r := got.Data.Repository
		if r == nil {
			return nil, fmt.Errorf("%s: GitHub answers no repository by that name", what)
		}
		if id, ok := fullDatabaseID(r.FullDatabaseID); !ok || id != repository {
			return nil, fmt.Errorf("%s: GitHub answers a repository whose id is not %d, or no id", what, repository)
		}
		var pulls []SeenPull
		for _, n := range r.PullRequests.Nodes {
			if n == nil {
				return nil, fmt.Errorf("%s: GitHub answered a pull request as null", what)
			}
			sp, err := seenPullOf(*n, repository, slug)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", what, err)
			}
			// A pull request closed while the listing reads is left out, as an issue is.
			if sp.Pull.State != "open" {
				continue
			}
			open[sp.Pull.Number] = sp.Pull
			if sp.Skip != "" {
				skipped = true
				if skip != nil {
					skip(sp.Pull.Number, sp.Skip)
				}
				continue
			}
			pulls = append(pulls, sp)
		}
		info := r.PullRequests.PageInfo
		last := !info.HasNextPage
		if err := sendSeen(ctx, &listing, at, CollectionRef(repository), pulls, last && !skipped, send); err != nil {
			return nil, err
		}
		if last {
			return open, nil
		}
		if info.EndCursor == nil || *info.EndCursor == "" {
			return nil, fmt.Errorf("%s: GitHub says there is a next page and names no cursor for it", what)
		}
		if c := *info.EndCursor; c == after || cursors[c] {
			return nil, fmt.Errorf("%s: GitHub's next cursor repeats one already read", what)
		}
		after = *info.EndCursor
		cursors[after] = true
	}
}

// sendSeen sends the changes of pulls, read at at, as the next parts of listing, each
// of at most 100 changes and 1 MiB; complete marks the last of them as the listing's
// complete last part, sent even with no change.
func sendSeen(ctx context.Context, listing *contracts.Listing, at, collection string, pulls []SeenPull, complete bool, send func(context.Context, contracts.ChangesSeen, []SeenPull) error) error {
	limit := contractLimits().seen
	envelope := size(contracts.ChangesSeen{Version: contracts.Version, Time: at, CollectionRef: collection, Listing: &contracts.Listing{ID: listing.ID, Part: 1 << 31, StartedAt: listing.StartedAt, Complete: true}})
	var part []SeenPull
	used := envelope
	flush := func(complete bool) error {
		listing.Part++
		l := *listing
		l.Complete = complete
		req := contracts.ChangesSeen{Version: contracts.Version, Time: at, CollectionRef: collection, Changes: []contracts.SeenChange{}, Listing: &l}
		for _, p := range part {
			req.Changes = append(req.Changes, p.Change)
		}
		sent := part
		part, used = nil, envelope
		return send(ctx, req, sent)
	}
	for _, p := range pulls {
		n := size(p.Change) + 1
		if len(part) == limit.changes || len(part) > 0 && used+n > contracts.MaxRequest {
			if err := flush(false); err != nil {
				return err
			}
		}
		part = append(part, p)
		used += n
	}
	if len(part) == 0 && !complete {
		return nil
	}
	return flush(complete)
}

// graphql sends query with vars, whose owner and name are Watch's repository, and reads
// the answer into out, a pointer, which each try sets to its zero value first, so an
// answer is never read with an earlier one's errors. A rate limit GraphQL answers in
// the body is waited out and the query sent again, as [Lister.ListOpenIssuesComplete]
// does. errs are the answer's
// errors: a FORBIDDEN or NOT_FOUND whose path is in a pull request's
// closingIssuesReferences, as for an issue the token cannot read, leaves those links
// out, one in its headRepository, as for a fork the token cannot read, leaves that
// repository null, and GraphQL's NOT_FOUND of one
// pull request leaves it null; any other fails the read. Only
// GitHub's type and message are said, never the query or the token.
func (w Watch) graphql(ctx context.Context, what, query string, vars map[string]any, out any, errs func() []gqlError) error {
	if _, err := w.repoPath(what); err != nil {
		return err
	}
	vars["owner"], vars["name"] = w.Repository.Owner, w.Repository.Name
	body := map[string]any{"query": query, "variables": vars}
	p := w.Pacer
	if p == nil {
		p = &Pacer{}
	}
	for try := 1; ; try++ {
		a, err := w.Client.send(ctx, p, w.Listing, what, http.MethodPost, "/graphql", w.Token.Token, body)
		if err != nil {
			return Scrubbed(err, w.Token.Token)
		}
		if a.status != http.StatusOK {
			return Scrubbed(a.err(what), w.Token.Token)
		}
		reflect.ValueOf(out).Elem().SetZero()
		if err := json.Unmarshal(a.body, out); err != nil {
			return unreadableAt(a.status, fmt.Sprintf("%s: GitHub's answer: %v", what, err), err)
		}
		if !rateLimited(errs()) || try == limitedTries {
			break
		}
		p.limited()
	}
	var fatal []gqlError
	for _, e := range errs() {
		// A pull request GraphQL does not find is its NOT_FOUND at pullRequest, which
		// [Watch.SeenPull] reads from the null it answers.
		notFound := e.Type == "NOT_FOUND" && slices.Contains(e.Path, any("pullRequest"))
		// An issue the token may not read is FORBIDDEN or NOT_FOUND under
		// closingIssuesReferences; any other error there fails the read, so links left
		// out are never sent as the pull request's.
		// So is a head repository the token may not read, as a private fork: the pull
		// request is then sent with no write_path.
		unread := (e.Type == "FORBIDDEN" || e.Type == "NOT_FOUND") &&
			(slices.Contains(e.Path, any("closingIssuesReferences")) || slices.Contains(e.Path, any("headRepository")))
		if !notFound && !unread {
			fatal = append(fatal, e)
		}
	}
	if len(fatal) > 0 {
		return graphQLErrors(what, fatal)
	}
	return nil
}

// seenPullOf is the pull request g of the repository whose id is repository as
// [SeenPull] has it. Its head branch is in that repository when GitHub returns the head
// repository with that id; a head repository GitHub returns as null, or with a null id,
// is another, which serve cannot reach. A head repository's id that is not one skips the
// pull request, see [SeenPull.Skip], so a change is never sent without its write_path by
// mistake; the other pull requests of a listing are still sent.
func seenPullOf(g gqlSeenPull, repository int64, slug string) (SeenPull, error) {
	state := "open"
	switch g.State {
	case "OPEN":
	case "CLOSED", "MERGED":
		state = "closed"
	default:
		return SeenPull{}, errors.New("GitHub's answer has a pull request with no state")
	}
	if g.Number <= 0 || !shaShape.MatchString(g.HeadRefOid) || g.HeadRefName == "" || g.BaseRefName == "" {
		return SeenPull{}, errors.New("GitHub's answer has a pull request with no number, head commit, head branch or base branch")
	}
	pr := PullRead{Number: g.Number, State: state, Merged: g.Merged, Draft: g.IsDraft, HeadSHA: g.HeadRefOid, HeadRef: g.HeadRefName, BaseRef: g.BaseRefName}
	switch g.Mergeable {
	case "MERGEABLE":
		pr.Mergeable = func() *bool { b := true; return &b }()
	case "CONFLICTING":
		pr.Mergeable = func() *bool { b := false; return &b }()
	}
	if g.Merged && g.MergeCommit != nil && shaShape.MatchString(g.MergeCommit.OID) {
		pr.MergeCommitSHA = g.MergeCommit.OID
	}
	var closing, messages []string
	if g.ClosingIssuesReferences != nil {
		for _, n := range g.ClosingIssuesReferences.Nodes {
			if n != nil {
				closing = append(closing, n.URL)
			}
		}
	}
	for _, n := range g.Commits.Nodes {
		if n != nil && n.Commit != nil {
			messages = append(messages, n.Commit.Message)
		}
	}
	fork, badHead := true, false
	if h := g.HeadRepository; h != nil && len(h.FullDatabaseID) > 0 && string(h.FullDatabaseID) != "null" {
		id, ok := fullDatabaseID(h.FullDatabaseID)
		badHead = !ok
		fork = !ok || id != repository
	}
	ch, skip := seenChange(g.Number, g.URL, g.Title, g.Body, g.HeadRefName, messages, closing)
	if badHead && skip == "" {
		skip = "GitHub's answer has a head repository whose id is not one"
	}
	// A change with no base_ref reads as one into the default branch, so a pull request
	// whose base branch the contract does not take gets no write_path either, and no run
	// writes to it.
	ch.BaseRef = BranchRef(g.BaseRefName)
	if !fork && ch.BaseRef != "" {
		ch.WritePath = BranchRef(g.HeadRefName)
	}
	// A login with @ may be an email address, which the contract's author_name never is.
	if g.Author != nil && !strings.Contains(g.Author.Login, "@") {
		ch.AuthorName = AuthorName(restLogin(g.Author.Login, g.Author.Typename))
	}
	if at, err := time.Parse(time.RFC3339, g.CreatedAt); err == nil {
		ch.CreatedAt = contracts.FormatTime(at)
	}
	// A change with every member at its limit and each character escaped is larger than a
	// request, and a text is never cut to fit one: without its body, every change fits.
	if size(ch) > contracts.MaxRequest-seenEnvelope {
		ch.Body, ch.BodyFormat = "", ""
	}
	byApp := slug != "" && g.Author != nil && g.Author.Typename == "Bot" &&
		(strings.EqualFold(g.Author.Login, slug) || strings.EqualFold(g.Author.Login, slug+"[bot]"))
	return SeenPull{Pull: pr, Change: ch, Skip: skip, Fork: fork, ByApp: byApp}, nil
}

// BranchRef is branch as a write_path or base_ref of a change, or as the default_ref of
// a collection: the branch when the contract's $defs.write_path takes it, empty when it
// is longer than the limit or has a character that [LineStopped] stops. It never cuts a
// branch, since a cut name is another branch.
func BranchRef(branch string) string {
	if branch == "" || !utf8.ValidString(branch) || tooLong(branch, contractLimits().seen.writePath) || strings.ContainsFunc(branch, LineStopped) {
		return ""
	}
	return branch
}

// seenChange is the pull request number as POST /v1/changes-seen sends it, from its
// page url, title, body, head branch, the messages of its newest commits, oldest first,
// and the addresses of the issues GitHub records it as closing, closing, and why it
// cannot be sent, empty when it can:
//   - ref is #number, as GitHub shows it, and change_kind [ChangeKindPullRequest];
//   - title is the first line of title, without the characters a line stops (see
//     [LineStopped]), cut at a character's boundary to the contract's limit; a title
//     with no visible character left cannot be sent;
//   - links are the addresses of closing that the contract takes, each once, up to its
//     limit;
//   - urls are the https addresses in body, see [bodyURLs];
//   - texts are the head branch, then the first line of each commit message, newest
//     first, each once its place has text; a text longer than the contract's limit, or
//     with U+0000, is left out, never cut, and those past the most a change has are
//     left out too;
//   - body is body without U+0000, cut to the contract's limit, with body_format
//     markdown; an empty one sends neither.
func seenChange(number int, url, title, body, branch string, messages, closing []string) (contracts.SeenChange, string) {
	limit := contractLimits().seen
	ch := contracts.SeenChange{Ref: "#" + strconv.Itoa(number), URL: url, ChangeKind: ChangeKindPullRequest, Links: []string{}, URLs: bodyURLs(body), Texts: []string{}}
	line, _, _ := strings.Cut(strings.ReplaceAll(title, "\r", "\n"), "\n")
	ch.Title = fitLine(line, limit.title)
	if ch.Body = cut(body, contractLimits().body); ch.Body != "" {
		ch.BodyFormat = FormatMarkdown
	}
	for _, l := range closing {
		if len(ch.Links) < limit.links && seenURL(l) && !slices.Contains(ch.Links, l) {
			ch.Links = append(ch.Links, l)
		}
	}
	texts := []string{branch}
	for i := len(messages) - 1; i >= 0; i-- {
		subject, _, _ := strings.Cut(messages[i], "\n")
		texts = append(texts, strings.TrimSuffix(subject, "\r"))
	}
	for _, t := range texts {
		if len(ch.Texts) == limit.texts {
			break
		}
		if t != "" && utf8.ValidString(t) && !strings.Contains(t, "\x00") && !tooLong(t, limit.text) {
			ch.Texts = append(ch.Texts, t)
		}
	}
	switch {
	case !seenURL(url):
		return ch, "its address is not an https URL the contract takes"
	case !HasVisible(ch.Title):
		return ch, "its title has no visible character"
	}
	return ch, ""
}

// urlCandidate matches an https address in a text: https:// and the characters an
// address may have, see [seenURL]. The match may end in punctuation of the sentence
// around it, which [bodyURLs] trims.
var urlCandidate = regexp.MustCompile(`https://[A-Za-z0-9._~!$&'()*+,;=:@/?#%\[\]-]+`)

// bodyURLs are the https addresses in body, in order, each once, up to the contract's
// limit: each match of [urlCandidate] without the punctuation that ends a sentence
// after it (.,;:!?'*) and without a closing ) or ] that has no opening one in it, as
// when the address is a Markdown link's, kept when the contract takes it, see
// [seenURL]. An address followed at once by a letter or a digit that an address cannot
// have, as é, is left out.
func bodyURLs(body string) []string {
	limit := contractLimits().seen
	out := []string{}
	for _, m := range urlCandidate.FindAllStringIndex(body, -1) {
		// An address that runs on into a character the contract's address cannot have,
		// as a letter of another script, is another address cut short: it is left out.
		if r, _ := utf8.DecodeRuneInString(body[m[1]:]); m[1] < len(body) && r >= utf8.RuneSelf && !unicode.IsSpace(r) && !unicode.IsPunct(r) {
			continue
		}
		u := body[m[0]:m[1]]
		for {
			trimmed := strings.TrimRight(u, ".,;:!?'*")
			if strings.HasSuffix(trimmed, ")") && strings.Count(trimmed, "(") < strings.Count(trimmed, ")") {
				trimmed = trimmed[:len(trimmed)-1]
			}
			if strings.HasSuffix(trimmed, "]") && strings.Count(trimmed, "[") < strings.Count(trimmed, "]") {
				trimmed = trimmed[:len(trimmed)-1]
			}
			if trimmed == u {
				break
			}
			u = trimmed
		}
		if seenURL(u) && !slices.Contains(out, u) {
			out = append(out, u)
			if len(out) == limit.urls {
				break
			}
		}
	}
	return out
}

// seenURL is whether the contract takes u as an address: the pattern and the length of
// definitions.schema.json's $defs.url.
func seenURL(u string) bool {
	l := contractLimits()
	return l.urlShape.MatchString(u) && !tooLong(u, l.url)
}
