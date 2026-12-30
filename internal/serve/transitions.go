package serve

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// The limits of a work item event's texts, as the contract has them, in characters.
const (
	maxEventSummary = 300
	maxEventText    = 65536
	// maxListedChecks is the most failed checks an event lists.
	maxListedChecks = 5
	// maxEndedChecks is the most checks change.checks_passed lists, and maxEndedBytes the
	// most bytes of its list: the event stays under [contracts.MaxRequest], with 16 KiB for
	// its other members.
	maxEndedChecks = 1000
	maxEndedBytes  = contracts.MaxRequest - 16<<10
)

// The summaries of the work item events, one line each that a person reads in Qory
// Apiary. base is the base branch's name; every text goes through [summaryLine].
var summaries = struct {
	conflicted, notConflicted    func(base string) string
	behind                       func(n int, base string) string
	upToDate                     func(base string) string
	checksFailed                 func(names []string) string
	checksPass, newCommits       string
	baseFailed                   func(base, tip string) string
	basePass, baseNewCommits     func(base string) string
	merged, closed, reopened     string
	ready, toDraft               string
	checksRunning, checksEnded   string
	noneFailed, notListed        string
	commented, approved, changes func(author string) string
}{
	conflicted:    func(base string) string { return "The pull request has merge conflicts with " + base + "." },
	notConflicted: func(base string) string { return "The pull request no longer has merge conflicts with " + base + "." },
	behind: func(n int, base string) string {
		if n == 1 {
			return "The pull request is 1 commit behind " + base + "."
		}
		return fmt.Sprintf("The pull request is %d commits behind %s.", n, base)
	},
	upToDate: func(base string) string { return "The pull request is up to date with " + base + "." },
	checksFailed: func(names []string) string {
		switch len(names) {
		case 0:
			return "Checks failed on the pull request."
		case 1:
			return "1 check failed on the pull request: " + names[0] + "."
		}
		return fmt.Sprintf("%d checks failed on the pull request: %s.", len(names), strings.Join(names, ", "))
	},
	checksPass:     "The checks on the pull request pass.",
	newCommits:     "The pull request has new commits.",
	baseFailed:     func(base, tip string) string { return "Checks fail on " + base + " at " + shortSha(tip) + "." },
	basePass:       func(base string) string { return "Checks pass on " + base + "." },
	baseNewCommits: func(base string) string { return "The branch " + base + " has new commits." },
	merged:         "The pull request was merged.",
	closed:         "The pull request was closed.",
	reopened:       "The pull request was reopened.",
	ready:          "The pull request is ready for review.",
	toDraft:        "The pull request was converted to a draft.",
	checksRunning:  "Checks are running on the pull request.",
	checksEnded:    "The checks on the pull request finished.",
	noneFailed:     "The checks on the pull request ended, and none failed.",
	notListed:      "Not all checks on the pull request can be listed.",
	commented:      func(author string) string { return author + " commented on the pull request." },
	approved:       func(author string) string { return author + " approved the pull request." },
	changes:        func(author string) string { return author + " requested changes on the pull request." },
}

// shortSha is the first 7 characters of a commit's sha, as GitHub shows it.
func shortSha(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// summaryLine is s as the contract's summary: one line, each character that a line
// stops (see [github.LineStopped]) and each run of white space made one space, and at
// most [maxEventSummary] characters, the last one "…" when s is cut.
func summaryLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if github.LineStopped(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxEventSummary {
		s = string(r[:maxEventSummary-1]) + "…"
	}
	return s
}

// pullReads is what serve read from GitHub about one watched pull request. Each field
// is optional: nil, or no comments, is not read, and changes nothing. Behind is
// behind_by of the compare of the base branch's tip with the head, and Checks the
// checks of the head: both are read for the head that Pull returned, or the record's
// head when Pull is nil, and for the tip that the base's reads have, or the record's
// tip when they have none. AllComments says that Comments are every comment and review
// made from [commentsOverlap] before comments_since, as the periodic check reads them:
// such a read alone moves comments_since, see [outbox.applyWatch].
type pullReads struct {
	Pull        *github.PullRead
	Behind      *int
	Checks      *github.ChecksRead
	Comments    []github.CommentRead
	AllComments bool
}

// baseReads is what serve read from GitHub about one base branch. Each field is
// optional: empty or nil is not read, and changes nothing. Checks are the checks of
// Tip, or of the record's tip when Tip is empty. IfTip, when set, is the tip the reads
// were made for: they are applied only while the record's tip is still IfTip, see
// [outbox.applyWatch].
type baseReads struct {
	Tip    string
	Checks *github.ChecksRead
	IfTip  string
}

// watchReads is what serve read from GitHub about one repository: its watched pull
// requests, by number, and their base branches, by name. At is when the read began,
// taken before its first request; zero is what a delivery has without a read, as a
// comment. Sweep is set by the periodic check, which forgets the comment keys seen
// long ago, see [watchedDraft.forgetSeen].
type watchReads struct {
	Pulls map[int]pullReads
	Bases map[string]baseReads
	At    time.Time
	Sweep bool
}

// stale is whether r began before at, the time of the newest read applied, so it may
// have read an older state; a read with no time is never stale.
func (r watchReads) stale(at time.Time) bool {
	return !r.At.IsZero() && r.At.Before(at)
}

// waiting is the states of the events of one subject that wait in the outbox, by kind,
// then by key, see [waitingOf].
type waiting map[string]map[string]string

// opens is the open keys of one kind: each key Qory Apiary took as open, delivered,
// unless its cleared event waits, then each key whose open event waits in the outbox,
// states, or is being sent. A key is cleared only when it is one of them: a cleared
// event queued in place of a waiting open event of the same key is sent instead, and
// one queued while the open event is sent follows it; Qory Apiary answers 204 to the
// cleared event of a key it never took.
func opens(delivered []string, states map[string]string) []string {
	var out []string
	for _, k := range delivered {
		if states[k] != contracts.EventCleared {
			out = append(out, k)
		}
	}
	for _, k := range sortedKeys(states) {
		if states[k] == contracts.EventOpen && !slices.Contains(delivered, k) {
			out = append(out, k)
		}
	}
	return out
}

// move is what a condition's events do: cleared are the keys to clear, opened the key
// to open, empty for none. A condition that holds with key clears each other open key,
// see [opens], and opens key unless it is open or is refused, the key whose event Qory
// Apiary refused, see [watchRefused]; one that ended clears each open key; one that is
// not known moves nothing.
type move struct {
	cleared []string
	opened  string
}

func moveOf(open []string, known, holds bool, key, refused string) move {
	switch {
	case !known:
		return move{}
	case !holds:
		return move{cleared: open}
	}
	m := move{opened: key}
	if key == refused {
		m.opened = ""
	}
	for _, k := range open {
		if k == key {
			m.opened = ""
		} else {
			m.cleared = append(m.cleared, k)
		}
	}
	return m
}

// keptMove is the move of a condition whose key is set when it starts and stays while it
// holds, as the head commit when a pull request is closed: one that holds opens key when
// no key is open, key is known and Qory Apiary did not refuse it, see [watchRefused]; one
// that ended clears each open key.
func keptMove(open []string, holds bool, key, refused string) move {
	switch {
	case !holds:
		return move{cleared: open}
	case len(open) > 0 || key == "" || key == refused:
		return move{}
	}
	return move{opened: key}
}

// pullEntry is the event of kind about the pull request number of the repository ref.
func pullEntry(ref string, number int, kind, state, key, summary string) eventEntry {
	return eventEntry{Repository: ref, Number: number, Kind: kind, Key: key, State: state, Summary: summaryLine(summary)}
}

// entries is the events of m, the cleared ones first: clearedSummary is the summary of
// a cleared key, opened that of the opened one.
func (m move) entries(at func(state, key, summary string) eventEntry, clearedSummary func(key string) string, opened string) []eventEntry {
	var out []eventEntry
	for _, k := range m.cleared {
		out = append(out, at(contracts.EventCleared, k, clearedSummary(k)))
	}
	if m.opened != "" {
		out = append(out, at(contracts.EventOpen, m.opened, opened))
	}
	return out
}

// listChecks is the failed checks that change.checks_failed lists, five at most, and
// whether one of them is not in last, the names listed before. Each name is one line, see
// [summaryLine], and a check whose name has no visible character is left out. The checks
// in last come first, so with more than five that fail the list stays as it is. Two
// checks may have one name, as jobs of two workflows, so each name in last is one check.
func listChecks(failed []github.FailedCheck, last []string) (list []github.FailedCheck, added bool) {
	var others []github.FailedCheck
	last = slices.Clone(last)
	for _, c := range failed {
		c.Name = summaryLine(c.Name)
		i := slices.Index(last, c.Name)
		switch {
		case c.Name == "":
		case i >= 0:
			list = append(list, c)
			last = slices.Delete(last, i, i+1)
		default:
			others = append(others, c)
		}
	}
	added = len(others) > 0 && len(list) < maxListedChecks
	list = append(list, others...)
	return list[:min(len(list), maxListedChecks)], added
}

// endedChecks is the checks that change.checks_passed lists, sorted, so that GitHub's
// order changes nothing, and whether the event holds: every check ended, none failed, the
// commit statuses were read too, and the list has 1 to [maxEndedChecks] checks and at most
// [maxEndedBytes]. Each name is one line, see [summaryLine], and a check whose name has no
// visible character is left out.
func endedChecks(c *github.ChecksRead) (list []contracts.EventCheck, holds bool) {
	for _, e := range c.Ended {
		if e.Name = summaryLine(e.Name); e.Name != "" {
			list = append(list, e)
		}
	}
	slices.SortFunc(list, func(a, b contracts.EventCheck) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.State, b.State))
	})
	if c.State != github.ChecksPassed || !c.StatusesRead || len(list) == 0 || len(list) > maxEndedChecks {
		return list, false
	}
	b, err := json.Marshal(list)
	return list, err == nil && len(b) <= maxEndedBytes
}

// endedHash is a hash of the head commit and of the list that change.checks_passed has.
func endedHash(head string, list []contracts.EventCheck) string {
	b, _ := json.Marshal(list)
	sum := sha256.Sum256(append([]byte(head), b...))
	return hex.EncodeToString(sum[:])
}

// baseEvents is the change.base_failed events of the base branch name of the repository
// ref, from what serve read, r, with the states of the base's events that wait in the
// outbox, states. It keeps in b the tip read, and changes nothing else in b: what Qory
// Apiary took as open changes only when it answers an event, see [watchDelivered]. It
// sends no request.
//
// The base fails when the checks of its tip failed, key the tip's sha. A new tip whose
// checks are pending or none keeps the key of the old tip open; once they finish, the
// old key is cleared, and the new tip's key opened when they failed.
func baseEvents(ref, name string, b *watchedBase, r baseReads, states map[string]string) []eventEntry {
	if r.Tip != "" {
		b.Tip = r.Tip
	}
	if r.Checks == nil || b.Tip == "" {
		return nil
	}
	holds := r.Checks.State == github.ChecksFailed
	m := moveOf(opens(b.Open, states), holds || r.Checks.State == github.ChecksPassed, holds, b.Tip, b.Refused)
	at := func(state, key, summary string) eventEntry {
		return eventEntry{Repository: ref, Base: name, Kind: contracts.EventChangeBaseFailed, Key: key, State: state, Summary: summaryLine(summary)}
	}
	return m.entries(at, func(string) string {
		if holds {
			return summaries.baseNewCommits(name)
		}
		return summaries.basePass(name)
	}, summaries.baseFailed(name, b.Tip))
}

// pullKinds are the kinds of a pull request's conditions that its merge or close
// clears, in the order their events are queued.
var pullKinds = []string{contracts.EventChangeConflicted, contracts.EventChangeOutOfDate, contracts.EventChangeChecksFailed, contracts.EventChangeChecksRunning, contracts.EventChangeChecksPassed}

// checkKinds are the kinds about the checks of a pull request, keyed by its head commit.
// The contract orders their events: a new head's open event is sent only after each
// cleared event of an older head is answered or dropped. So [pullEvents] queues the
// cleared events first, and [eventSender.step] sends an open one after the older events
// of these kinds.
var checkKinds = []string{contracts.EventChangeChecksFailed, contracts.EventChangeChecksRunning, contracts.EventChangeChecksPassed}

// pullEvents is the events of the conditions of the pull request number of the
// repository ref, d, from what serve read, r, at now, with the states of its events that
// wait in the outbox, w; b is the record of its base branch, whose tip [baseEvents] has
// set from the same reads. A key is open as [opens] has it. It keeps in d the head read,
// closed_at and the checks listed, and changes nothing else in d: what Qory Apiary
// took as open changes only when it answers an event, see [watchDelivered]. It sends no
// request.
//
//   - change.conflicted holds when GitHub's mergeable is false, key {head}/{base tip};
//     mergeable null, still computed, changes nothing.
//   - change.out_of_date holds when the head is behind the base's tip, key
//     {head}/{base tip}; a read without how far behind changes nothing.
//   - change.checks_failed holds when the head's checks failed, key {head}. A new head
//     clears the old key at once; checks pending or none change nothing else. It is
//     queued again, with its key open, when another check of the head fails, see
//     [listChecks].
//   - change.checks_running holds while a check of the head runs, key {head}, whether
//     or not another check failed. A new head clears the old key at once.
//   - change.checks_passed holds when every check of the head ended and none failed, key
//     {head}, see [endedChecks]. Any other read of the checks, or a new head, clears it. It
//     is queued again, with its key open, when its list changes.
//   - change.handed_over holds while the pull request read open is no draft, key the
//     head when it became one, see [keptMove]: new commits keep that key.
//   - A pull request read merged sends change.accepted, key the merge commit, once, and
//     one read closed without a merge opens change.closed, key its head then. Either
//     clears each open condition of [pullKinds], and sets closed_at; a merge also clears
//     change.closed. A pull request read open again clears change.closed.
//   - Nothing else is sent for a pull request closed before and not read again.
func pullEvents(ref string, number int, d *watchedDraft, b *watchedBase, r pullReads, w waiting, now time.Time) []eventEntry {
	at := func(kind string) func(state, key, summary string) eventEntry {
		return func(state, key, summary string) eventEntry {
			return pullEntry(ref, number, kind, state, key, summary)
		}
	}
	if p := r.Pull; p != nil {
		if p.HeadSHA != "" {
			d.HeadSHA = p.HeadSHA
		}
		if p.State == "closed" {
			if d.ClosedAt.IsZero() {
				d.ClosedAt = now
			}
			d.Merged = p.Merged
			summary := summaries.closed
			if p.Merged {
				summary = summaries.merged
			}
			var out []eventEntry
			for _, kind := range pullKinds {
				for _, key := range opens(d.Open[kind], w[kind]) {
					out = append(out, at(kind)(contracts.EventCleared, key, summary))
				}
			}
			kind := contracts.EventChangeClosed
			closed := opens(d.Open[kind], w[kind])
			if !p.Merged {
				m := keptMove(closed, true, d.HeadSHA, d.Refused[kind])
				return append(out, m.entries(at(kind), nil, summaries.closed)...)
			}
			out = append(out, move{cleared: closed}.entries(at(kind), func(string) string { return summaries.merged }, "")...)
			// change.accepted is open alone: it is never cleared.
			kind = contracts.EventChangeAccepted
			m := keptMove(opens(d.Open[kind], w[kind]), true, p.MergeCommitSHA, d.Refused[kind])
			return append(out, m.entries(at(kind), nil, summaries.merged)...)
		}
		d.ClosedAt, d.Merged = time.Time{}, false
	}
	if !d.ClosedAt.IsZero() {
		return nil
	}
	var out []eventEntry
	if p := r.Pull; p != nil {
		kind := contracts.EventChangeClosed
		m := keptMove(opens(d.Open[kind], w[kind]), false, "", "")
		out = append(out, m.entries(at(kind), func(string) string { return summaries.reopened }, "")...)
		kind = contracts.EventChangeHandedOver
		m = keptMove(opens(d.Open[kind], w[kind]), !p.Draft, d.HeadSHA, d.Refused[kind])
		out = append(out, m.entries(at(kind), func(string) string { return summaries.toDraft }, summaries.ready)...)
	}
	head, tip, base := d.HeadSHA, b.Tip, d.BaseBranch
	key := head + "/" + tip
	both := head != "" && tip != ""
	// moved is the summary of a key of head/tip that a new head or a new tip replaced.
	moved := func(old string) string {
		if oldHead, _, _ := strings.Cut(old, "/"); oldHead != head {
			return summaries.newCommits
		}
		return summaries.baseNewCommits(base)
	}

	kind := contracts.EventChangeConflicted
	if r.Pull != nil && r.Pull.Mergeable != nil {
		holds := !*r.Pull.Mergeable
		m := moveOf(opens(d.Open[kind], w[kind]), !holds || both, holds, key, d.Refused[kind])
		out = append(out, m.entries(at(kind), func(old string) string {
			if holds {
				return moved(old)
			}
			return summaries.notConflicted(base)
		}, summaries.conflicted(base))...)
	}

	kind = contracts.EventChangeOutOfDate
	if r.Behind != nil {
		holds := *r.Behind > 0
		m := moveOf(opens(d.Open[kind], w[kind]), !holds || both, holds, key, d.Refused[kind])
		out = append(out, m.entries(at(kind), func(old string) string {
			if holds {
				return moved(old)
			}
			return summaries.upToDate(base)
		}, summaries.behind(*r.Behind, base))...)
	}

	// checks are the events of the kinds of [checkKinds], and names the failed checks.
	var checks []eventEntry
	var names []string
	if r.Checks != nil {
		for _, c := range r.Checks.Failed {
			names = append(names, c.Name)
		}
	}
	kind = contracts.EventChangeChecksFailed
	open := opens(d.Open[kind], w[kind])
	switch {
	case head == "":
	case r.Checks != nil && (r.Checks.State == github.ChecksFailed || r.Checks.State == github.ChecksPassed):
		holds := r.Checks.State == github.ChecksFailed
		m := moveOf(open, true, holds, head, d.Refused[kind])
		var last []string
		if d.Listed.Key == head {
			last = d.Listed.Names
		}
		list, added := listChecks(r.Checks.Failed, last)
		if holds && added && head != d.Refused[kind] {
			m.opened = head
		}
		events := m.entries(at(kind), func(old string) string {
			if old != head {
				return summaries.newCommits
			}
			return summaries.checksPass
		}, summaries.checksFailed(names))
		if m.opened != "" {
			events[len(events)-1].Checks = list
			d.Listed = listedChecks{Key: head}
			for _, c := range list {
				d.Listed.Names = append(d.Listed.Names, c.Name)
			}
		}
		checks = append(checks, events...)
	case r.Checks != nil || r.Pull != nil:
		checks = append(checks, newHead(at(kind), open, head)...)
	}

	kind = contracts.EventChangeChecksRunning
	open = opens(d.Open[kind], w[kind])
	switch {
	case head == "":
	case r.Checks != nil:
		m := moveOf(open, true, r.Checks.Running, head, d.Refused[kind])
		checks = append(checks, m.entries(at(kind), func(old string) string {
			if old != head {
				return summaries.newCommits
			}
			return summaries.checksEnded
		}, summaries.checksRunning)...)
	case r.Pull != nil:
		checks = append(checks, newHead(at(kind), open, head)...)
	}

	kind = contracts.EventChangeChecksPassed
	open = opens(d.Open[kind], w[kind])
	switch {
	case head == "":
	case r.Checks != nil:
		list, holds := endedChecks(r.Checks)
		m := moveOf(open, true, holds, head, d.Refused[kind])
		hash := endedHash(head, list)
		if holds && hash != d.EndedHash && head != d.Refused[kind] {
			m.opened = head
		}
		events := m.entries(at(kind), func(old string) string {
			switch {
			case old != head:
				return summaries.newCommits
			case r.Checks.State == github.ChecksFailed:
				return summaries.checksFailed(names)
			case r.Checks.Running:
				return summaries.checksRunning
			}
			return summaries.notListed
		}, summaries.noneFailed)
		if m.opened != "" {
			events[len(events)-1].Ended = list
			d.EndedHash = hash
		}
		checks = append(checks, events...)
	case r.Pull != nil:
		checks = append(checks, newHead(at(kind), open, head)...)
	}

	// Each cleared event goes before the open ones, see [checkKinds].
	slices.SortStableFunc(checks, func(a, b eventEntry) int { return strings.Compare(a.State, b.State) })
	return append(out, checks...)
}

// newHead is the cleared events of each open key of a kind keyed by the head commit,
// open, that is not head: the pull request has new commits.
func newHead(at func(state, key, summary string) eventEntry, open []string, head string) []eventEntry {
	var out []eventEntry
	for _, k := range open {
		if k != head {
			out = append(out, at(contracts.EventCleared, k, summaries.newCommits))
		}
	}
	return out
}

// commentEvents is a change.review_commented event for each comment and review of the
// pull request number of the repository ref, d, that serve read, oldest first, every
// author's, bots' too, except those whose events Qory Apiary took already, see
// [watchedDraft.Seen], those made or submitted before [watchedDraft.CommentsFrom], and
// the comment with the verification, which the bot of the App with slug wrote, see
// [github.CommentRead.IsVerification].
// A review with a body sends the body; an approved or changes_requested review with no
// body sends an empty text and its state in the summary; any other review with no body,
// commented or dismissed, sends nothing. The key is the comment's node_id. It changes nothing in d and sends no request.
func commentEvents(slug, ref string, number int, d *watchedDraft, comments []github.CommentRead) []eventEntry {
	comments = slices.Clone(comments)
	slices.SortStableFunc(comments, func(a, b github.CommentRead) int { return a.At.Compare(b.At) })
	var out []eventEntry
	queued := map[string]bool{}
	for _, c := range comments {
		if c.NodeID == "" || queued[c.NodeID] || c.IsVerification(slug) {
			continue
		}
		if _, ok := d.Seen[c.NodeID]; ok || c.At.Before(d.CommentsFrom) {
			continue
		}
		author := authorName(c.Author)
		summary := summaries.commented(author)
		if c.Kind == github.CommentReview {
			switch c.ReviewState {
			case "approved":
				summary = summaries.approved(author)
			case "changes_requested":
				summary = summaries.changes(author)
			default:
				if c.Body == "" {
					continue
				}
			}
		}
		queued[c.NodeID] = true
		e := pullEntry(ref, number, contracts.EventChangeReviewCommented, contracts.EventOpen, c.NodeID, summary)
		e.Comment = &contracts.EventComment{AuthorName: author, Text: eventText(c.Body), URL: c.URL}
		e.CommentAt = c.At
		out = append(out, e)
	}
	return out
}

// authorName is the login as the contract's author_name, see [github.AuthorName], and
// ghost when nothing visible is left, as GitHub shows a deleted account.
func authorName(login string) string {
	if name := github.AuthorName(login); name != "" {
		return name
	}
	return "ghost"
}

// eventText is the body as the contract's text: without U+0000, which the contract
// refuses, cut to [maxEventText] characters.
func eventText(body string) string {
	body = strings.ReplaceAll(strings.ToValidUTF8(body, ""), "\x00", "")
	if utf8.RuneCountInString(body) <= maxEventText {
		return body
	}
	return string([]rune(body)[:maxEventText])
}

// applyWatch runs the transitions of the repository of the collection ref on what serve
// read from GitHub, reads, and queues their events in o. The webhook handlers and the
// periodic check call it once they have read GitHub: it sends no request.
//
// It holds the repository's lock, see [updateWatched], from the read of the record to
// its save. It sets the tip of each base in reads.Bases, adding a base the record has
// not, and runs [baseEvents]; then for each pull request in reads.Pulls that the record
// watches, it sets the base branch that the pull request read has, and runs [pullEvents]
// and [commentEvents]. A pull request the record does not watch is left
// out. A condition is moved only for a pull request in reads.Pulls, so a
// caller that read a base passes each open pull request into that base, with what it
// read about each.
//
// A read never moves a record back: a base, or a pull request, whose newest read applied
// began after reads did, see [watchReads.At], is left as it is, and so is a pull request
// whose base is, since how far it is behind was read against that base's tip. Their
// comments are still queued. A base whose reads name IfTip is left as it is once its tip
// is another. The checks of a pull request read before a check run started on its head,
// see [watchedDraft.ChecksFrom], are left out alone, and the rest of the read is applied.
// A base or a pull request keeps the time of a read that read something of
// it. shortcut: one time for all that is read of a pull request or a base,
// so a read of a part, as a check_suite's of the checks, leaves out a fuller read that
// began before it, until the next delivery or periodic check; keep a time per part if
// that shows.
//
// The events wait in o until the sender delivers them: what Qory Apiary took as open,
// and the comments seen, change only when it answers, see [watchDelivered] and
// [watchRefused]. The transitions read the events that wait, so an open event that
// waits is not queued again, and one whose condition ended, whose key moved or whose
// pull request closed is cleared, see [opens].
//
// The periodic check's read of the comments, see [pullReads.AllComments], moves
// comments_since to the time the read began, or to the oldest comment it read whose
// event Qory Apiary has not taken, whichever is earlier; the next read starts
// [commentsOverlap] before it. No other read moves it, so a comment whose webhook never
// came, or whose event was dropped undelivered, is read and sent by the next check.
func (o *outbox) applyWatch(ref string, reads watchReads) error {
	now := o.clock()
	return updateWatched(o.store, ref, now, func(w *watched) error {
		pulls, bases, err := waitingOf(o.store, ref)
		if err != nil {
			return err
		}
		var events []eventEntry
		for _, name := range sortedKeys(reads.Bases) {
			b, r := w.base(name), reads.Bases[name]
			if reads.stale(b.ReadAt) || r.IfTip != "" && b.Tip != r.IfTip {
				continue
			}
			if !reads.At.IsZero() && (r.Tip != "" || r.Checks != nil) {
				b.ReadAt = reads.At
			}
			events = append(events, baseEvents(ref, name, b, r, bases[name])...)
		}
		for _, n := range sortedKeys(reads.Pulls) {
			d := w.Drafts[n]
			if d == nil {
				continue
			}
			r := reads.Pulls[n]
			base := d.BaseBranch
			if r.Pull != nil && r.Pull.BaseRef != "" {
				base = r.Pull.BaseRef
			}
			if !reads.stale(d.ReadAt) && !reads.stale(w.base(base).ReadAt) {
				if !reads.At.IsZero() && (r.Pull != nil || r.Behind != nil || r.Checks != nil) {
					d.ReadAt = reads.At
				}
				d.BaseBranch = base
				if reads.stale(d.ChecksFrom) {
					r.Checks = nil
				}
				events = append(events, pullEvents(ref, n, d, w.base(base), r, pulls[n], now)...)
				if r.Behind != nil {
					d.BehindAt = d.HeadSHA + "/" + w.base(base).Tip
				}
			}
			comments := commentEvents(o.slug(), ref, n, d, r.Comments)
			events = append(events, comments...)
			if r.AllComments && !reads.At.IsZero() {
				// The next read starts at the oldest comment read whose event Qory Apiary
				// has not taken, so a comment dropped undelivered is read and sent again.
				since := reads.At
				for _, e := range comments {
					if e.CommentAt.Before(since) {
						since = e.CommentAt
					}
				}
				d.CommentsSince = since
			}
		}
		if reads.Sweep {
			for _, d := range w.Drafts {
				d.forgetSeen()
			}
		}
		for _, e := range events {
			if err := o.queue(e); err != nil {
				return err
			}
		}
		return nil
	})
}

// waitingOf is the states of the events of the conditions of the repository ref that
// wait in the outbox of the store st, or are being sent: of its pull requests, by
// number, and of its base branches' change.base_failed, by name, then by key.
func waitingOf(st *store.Store, ref string) (map[int]waiting, map[string]map[string]string, error) {
	pulls, bases := map[int]waiting{}, map[string]map[string]string{}
	err := st.Each(nsEventsOut, func(_ string, v []byte) error {
		var e eventEntry
		if json.Unmarshal(v, &e) != nil || e.Repository != ref || e.Kind == contracts.EventChangeReviewCommented {
			return nil
		}
		if e.Number == 0 {
			if bases[e.Base] == nil {
				bases[e.Base] = map[string]string{}
			}
			bases[e.Base][e.Key] = e.State
			return nil
		}
		if pulls[e.Number] == nil {
			pulls[e.Number] = waiting{}
		}
		if pulls[e.Number][e.Kind] == nil {
			pulls[e.Number][e.Kind] = map[string]string{}
		}
		pulls[e.Number][e.Kind][e.Key] = e.State
		return nil
	})
	return pulls, bases, err
}

// base is the record of the base branch name, added when the record has none.
func (w *watched) base(name string) *watchedBase {
	b := w.Bases[name]
	if b == nil {
		b = &watchedBase{}
		w.Bases[name] = b
	}
	return b
}

func sortedKeys[K int | string, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// watchDelivered is the sender's delivered hook: it keeps in the record what Qory
// Apiary took from each event it answered with a signed 2xx: an open event adds its key
// to the open keys of its kind, and a cleared event drops that key alone, see
// [took]. A comment's event adds its key to the comments seen; comments_since moves
// only with the periodic check's read, see [outbox.applyWatch]. An event of a pull
// request or base the record no longer has changes nothing. A failure is logged with
// the event's kind and key.
func watchDelivered(o *outbox, log *slog.Logger) func(eventEntry) {
	return func(e eventEntry) {
		now := o.clock()
		err := updateWatched(o.store, e.Repository, now, func(w *watched) error {
			if e.Number == 0 {
				if b := w.Bases[e.Base]; b != nil && e.Kind == contracts.EventChangeBaseFailed {
					b.Open = took(b.Open, e.State, e.Key)
				}
				return nil
			}
			d := w.Drafts[e.Number]
			switch {
			case d == nil:
			case e.Kind == contracts.EventChangeReviewCommented:
				if d.Seen == nil {
					d.Seen = map[string]int64{}
				}
				d.Seen[e.Key] = now.Unix()
			default:
				d.took(e.Kind, e.State, e.Key)
			}
			return nil
		})
		if err != nil {
			log.Error("keeping what Qory Apiary took from a work item event", slog.String("kind", e.Kind), slog.String("key", e.Key), slog.String("error", err.Error()))
		}
	}
}

// watchRefused is the sender's dropped hook. An event that Qory Apiary refused, see
// [eventSender], counts as handled, so it is not sent again: a comment's event keeps
// its key as seen, as a delivered one does, and a condition's event keeps its key as
// refused for its pull request or base and kind, see [move]; a refused cleared event
// also drops its key from the open keys. An event dropped for another reason changes
// nothing but the checks listed, which it forgets, so the next read queues it again. A
// failure is logged with the event's kind and key.
func watchRefused(o *outbox, log *slog.Logger) func(eventEntry, bool) {
	return func(e eventEntry, refused bool) {
		if !refused && len(e.Checks) == 0 && len(e.Ended) == 0 {
			return
		}
		now := o.clock()
		err := updateWatched(o.store, e.Repository, now, func(w *watched) error {
			if !refused {
				d := w.Drafts[e.Number]
				switch {
				case d == nil:
				case len(e.Ended) > 0:
					if d.EndedHash == endedHash(e.Key, e.Ended) {
						d.EndedHash = ""
					}
				case d.Listed.Key == e.Key:
					d.Listed = listedChecks{}
				}
				return nil
			}
			if e.Number == 0 {
				if b := w.Bases[e.Base]; b != nil && e.Kind == contracts.EventChangeBaseFailed {
					b.Refused = e.Key
					if e.State == contracts.EventCleared {
						b.Open = took(b.Open, e.State, e.Key)
					}
				}
				return nil
			}
			d := w.Drafts[e.Number]
			switch {
			case d == nil:
			case e.Kind == contracts.EventChangeReviewCommented:
				if d.Seen == nil {
					d.Seen = map[string]int64{}
				}
				d.Seen[e.Key] = now.Unix()
			default:
				if d.Refused == nil {
					d.Refused = map[string]string{}
				}
				d.Refused[e.Kind] = e.Key
				if e.State == contracts.EventCleared {
					d.took(e.Kind, e.State, e.Key)
				}
			}
			return nil
		})
		if err != nil {
			log.Error("keeping a work item event Qory Apiary did not take", slog.String("kind", e.Kind), slog.String("key", e.Key), slog.String("error", err.Error()))
		}
	}
}

// watchSubjectOf is the sender's subject hook: the newest change_request_id and target
// of a watched pull request, see [watchedSubject], or for a person's pull request, see
// [watchedDraft.Person], its change_ref, the repository's collection and #number, as
// changes seen sent its ref.
func watchSubjectOf(st *store.Store) func(string, int) (eventSubject, bool, error) {
	return func(ref string, number int) (eventSubject, bool, error) {
		id, target, ok, err := watchedSubject(st, ref, number)
		if ok && id == "" {
			return eventSubject{ChangeRef: &contracts.EventChangeRef{Collection: ref, Ref: "#" + strconv.Itoa(number)}}, true, err
		}
		return eventSubject{ChangeRequestID: id, Target: target}, ok, err
	}
}
