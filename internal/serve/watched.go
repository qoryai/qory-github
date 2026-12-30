package serve

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// nsWatched is the store's namespace of the pull requests serve watches: one record of
// a repository, [watched], by its collection's key, holding each pull request serve
// opened or updated there from a change_request entry, each pull request of a person
// that Qory Apiary took in changes seen, see [watchSeen], and the base branches they go
// into. shortcut: one record holds every watched pull request of a repository, and each
// change writes it whole; split it by pull request if a repository's open pull requests
// make it slow. Every change of a record goes through [updateWatched]. A record is dropped with
// the repository's other records, see [dropRepositoryRecords], when its collection is
// unlinked, see [dropWatched], and with the adapter record's state, see [recordState].
const nsWatched = "watched"

// closedKept is how long a record keeps a pull request after it was closed or merged:
// [updateWatched] drops it once that long has passed since its closed_at, and no
// condition of it is held, see [conditionHeld].
const closedKept = 30 * 24 * time.Hour

// watched is the record of one repository in [nsWatched]: its pull requests, by
// number, and the base branches they go into, by name.
type watched struct {
	Drafts map[int]*watchedDraft   `json:"drafts,omitempty"`
	Bases  map[string]*watchedBase `json:"bases,omitempty"`
}

// watchedDraft is one pull request serve opened or updated from a change_request
// entry, or one of a person, see [watchSeen]. ChangeRequestID and Target are those of
// the newest entry applied to it, as the entry wrote them: every event about the pull
// request names them. A person's pull request has none, see [watchedDraft.byRun], and
// its events name it by change_ref. Person says the pull request is a person's, see
// [watchSeen]: no entry applies to it, see [github.Client.SubmitDraft], so it is never
// sent under both subjects. BehindAt is the head and
// the base tip, head/tip, of the compare applied last. Installation is the installation that reached the
// repository then. HeadBranch and BaseBranch are the entry's branch and base branch,
// or for a person's pull request the branches GitHub returned; a head branch in a fork
// is empty, since a branch of that name in the repository is another. HeadSHA is the
// head commit as GitHub last returned it, to the call that opened, updated or kept the pull request or to a read of it,
// empty while neither returned one. ClosedAt is when serve saw the
// pull request closed or merged, zero while it is open, and Merged whether it was merged. ReadAt is when the newest read
// of GitHub applied to it began, see [watchReads.At], or when the answer of the call that
// opened, updated or kept it was read, whichever is newer.
//
// Open holds, by event kind, the keys of the conditions that Qory Apiary took as open,
// sorted: a key is added only after Qory Apiary answers its open event with a signed
// 204, and leaves only when its cleared event gets one, see [watchedDraft.took], so a
// key whose cleared event is not delivered stays while a newer key opens. Refused holds,
// by event kind, the key of the last event of a condition that Qory Apiary refused: the
// transitions do not open that key again, see [watchRefused]. shortcut: one key per
// kind, so a key refused before another was refused is queued again if it holds again,
// and is refused and logged again; keep a set if that shows in the log.
//
// CommentsSince is the time from which the periodic check next reads the comments,
// less [commentsOverlap]: the time its last read began, or the oldest comment it read
// whose event Qory Apiary had not taken, see [outbox.applyWatch]. Seen are the keys of
// the comments whose events Qory Apiary took lately, each with when, so a comment read
// twice is sent once. CommentsFrom is, for a person's pull request, when Qory Apiary
// first took it in changes seen, see [watchSeen]: a comment or a review made before it
// is not sent. It is zero for a pull request a change_request entry opened, whose
// comments are all sent.
//
// Listed are the names of the failed checks that the last change.checks_failed queued
// had, and its key, so the event is sent again only for another check, see [listChecks].
// EndedHash is the [endedHash] of the last change.checks_passed queued, so the event is
// sent again when its list changes. ChecksFrom is when a check run last started on the
// head: the checks of a read that began before it are left out, see [outbox.applyWatch].
//
// Verification is the outcome in the comment that the adapter keeps on the pull request,
// nil when it wrote none, and VerificationNewer whether that comment says that newer
// commits have not been verified, see [Adapter.keepVerification].
type watchedDraft struct {
	ChangeRequestID string              `json:"change_request_id"`
	Target          contracts.Target    `json:"target"`
	Installation    int64               `json:"installation"`
	HeadBranch      string              `json:"head_branch"`
	BaseBranch      string              `json:"base_branch"`
	HeadSHA         string              `json:"head_sha,omitempty"`
	ClosedAt        time.Time           `json:"closed_at,omitzero"`
	Merged          bool                `json:"merged,omitempty"`
	ReadAt          time.Time           `json:"read_at,omitzero"`
	Open            map[string][]string `json:"open,omitempty"`
	Refused         map[string]string   `json:"refused,omitempty"`
	CommentsSince   time.Time           `json:"comments_since,omitzero"`
	Seen            map[string]int64    `json:"seen,omitempty"`
	Person          bool                `json:"person,omitempty"`
	BehindAt        string              `json:"behind_at,omitempty"`
	CommentsFrom    time.Time           `json:"comments_from,omitzero"`
	Listed          listedChecks        `json:"listed,omitzero"`
	EndedHash       string              `json:"ended_hash,omitempty"`
	ChecksFrom      time.Time           `json:"checks_from,omitzero"`

	Verification      *contracts.ChangeVerification `json:"verification,omitempty"`
	VerificationNewer bool                          `json:"verification_newer,omitempty"`
}

// listedChecks are the names of the failed checks of the head commit Key.
type listedChecks struct {
	Key   string   `json:"key"`
	Names []string `json:"names"`
}

// watchedBase is a base branch that a watched pull request goes into. Tip is its head
// commit as serve last read it, and ReadAt when the newest read of GitHub applied to it
// began, see [watchReads.At]. Open are the keys of its change.base_failed that Qory
// Apiary took as open, as [watchedDraft.Open] has them, and Refused the key of the last
// of them Qory Apiary refused, as [watchedDraft.Refused] has it.
type watchedBase struct {
	Tip     string    `json:"tip,omitempty"`
	ReadAt  time.Time `json:"read_at,omitzero"`
	Open    []string  `json:"open,omitempty"`
	Refused string    `json:"refused,omitempty"`
}

// byRun is whether a change_request entry opened or updated the pull request: its
// events name the entry's change_request_id and target, and it has a
// change.base_failed of its base. A person's pull request has neither, see
// [watchedDraft.Person].
func (d *watchedDraft) byRun() bool { return d.ChangeRequestID != "" && !d.Person }

// unmoved is whether the person's pull request d, read open as pr into a base whose
// tip is tip, has the head and the base tip that the compare applied last was read
// for, see [watchedDraft.BehindAt], so how far it is behind is as that compare had it.
func (d *watchedDraft) unmoved(pr github.PullRead, tip string) bool {
	return d != nil && !d.byRun() && tip != "" && d.BehindAt == pr.HeadSHA+"/"+tip
}

// seenKept is how long before comments_since a comment key seen is kept: a read of the
// comments starts [commentsOverlap] before comments_since, so it never reads again a
// comment whose key [watchedDraft.forgetSeen] forgets.
const seenKept = time.Hour

// forgetSeen forgets each comment key seen more than [seenKept] before comments_since.
// A key is seen once Qory Apiary took its event, which is after the comment was made.
func (d *watchedDraft) forgetSeen() {
	from := d.CommentsSince.Add(-seenKept).Unix()
	for k, at := range d.Seen {
		if at < from {
			delete(d.Seen, k)
		}
	}
}

// took keeps in d what Qory Apiary took of the event of kind with key in state, see
// [took].
func (d *watchedDraft) took(kind, state, key string) {
	keys := took(d.Open[kind], state, key)
	if len(keys) == 0 {
		delete(d.Open, kind)
		return
	}
	if d.Open == nil {
		d.Open = map[string][]string{}
	}
	d.Open[kind] = keys
}

// took is the open keys of one kind, keys, once Qory Apiary took an event with key in
// state: an open event adds key, a cleared event drops key alone. keys is not changed.
func took(keys []string, state, key string) []string {
	keys = slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return k == key })
	if state == contracts.EventOpen {
		keys = append(keys, key)
		slices.Sort(keys)
	}
	return keys
}

// conditionHeld is whether a condition of one kind may be open in Qory Apiary: it took
// a key as open, delivered, or an open event waits in the outbox, states, or is being
// sent, see [opens]. A delivered key whose cleared event waits is held until that event
// is delivered.
func conditionHeld(delivered []string, states map[string]string) bool {
	return len(delivered) > 0 || len(opens(nil, states)) > 0
}

// heldDraft is whether a condition of the pull request d is held, see [conditionHeld],
// with the states of its events that wait in the outbox, w.
func heldDraft(d *watchedDraft, w waiting) bool {
	for _, kind := range pullKinds {
		if conditionHeld(d.Open[kind], w[kind]) {
			return true
		}
	}
	return false
}

// endPending is whether d is closed, less than [closedKept] before now, and Qory Apiary
// has not taken or refused the event of its end: change.accepted for a merged pull
// request, change.closed for one closed without a merge. The periodic check reads it
// until then, so an end event dropped undelivered is sent again; past [closedKept] the
// record drops it, see [watched.prune], whether or not Qory Apiary took the event.
// shortcut: a change.closed refused before the pull request was reopened counts for a
// later close too; keep the refused key per close if that shows.
func (d *watchedDraft) endPending(now time.Time) bool {
	if d.ClosedAt.IsZero() || !now.Before(d.ClosedAt.Add(closedKept)) {
		return false
	}
	kind := contracts.EventChangeClosed
	if d.Merged {
		kind = contracts.EventChangeAccepted
	}
	return len(d.Open[kind]) == 0 && d.Refused[kind] == ""
}

// prune drops each pull request closed [closedKept] or longer before now, and each base
// that no open pull request goes into, unless a condition of it is held, see
// [conditionHeld]: a pull request's, or the base's change.base_failed. pulls and bases
// are the states of the events that wait in the outbox, see [waitingOf].
func (w *watched) prune(now time.Time, pulls map[int]waiting, bases map[string]map[string]string) {
	for n, d := range w.Drafts {
		if !d.ClosedAt.IsZero() && !now.Before(d.ClosedAt.Add(closedKept)) && !heldDraft(d, pulls[n]) {
			delete(w.Drafts, n)
		}
	}
	for name, b := range w.Bases {
		if conditionHeld(b.Open, bases[name]) {
			continue
		}
		used := false
		for _, d := range w.Drafts {
			used = used || (d.ClosedAt.IsZero() && d.BaseBranch == name)
		}
		if !used {
			delete(w.Bases, name)
		}
	}
}

// keptFor is how long the store keeps the record: for good while a pull request is
// open, or a condition of a closed pull request or of a base is held, see
// [conditionHeld]; else until [closedKept] after the newest closed_at, so the store's
// sweep drops a record whose pull requests are all closed. ok is false for a record that
// holds nothing, which is not kept. pulls and bases are as [watched.prune] has them.
func (w *watched) keptFor(now time.Time, pulls map[int]waiting, bases map[string]map[string]string) (ttl time.Duration, ok bool) {
	if len(w.Drafts) == 0 && len(w.Bases) == 0 {
		return 0, false
	}
	for name, b := range w.Bases {
		if conditionHeld(b.Open, bases[name]) {
			return 0, true
		}
	}
	var newest time.Time
	for n, d := range w.Drafts {
		if d.ClosedAt.IsZero() || heldDraft(d, pulls[n]) {
			return 0, true
		}
		if d.ClosedAt.After(newest) {
			newest = d.ClosedAt
		}
	}
	return max(newest.Add(closedKept).Sub(now), time.Second), true
}

// hasOpen is whether the record has an open pull request that a change_request entry
// opened, see [watchedDraft.byRun]: the deliveries of a commit of its repository are
// kept, see [watchedOpen]. A person's pull request is watched by its head alone.
func (w *watched) hasOpen() bool {
	for _, d := range w.Drafts {
		if d.ClosedAt.IsZero() && d.byRun() {
			return true
		}
	}
	return false
}

// shas are the commits of the record that a delivery about a commit is kept for: the
// head of each open pull request and the tip of each base whose checks serve reads,
// see [watched.baseChecked].
func (w *watched) shas() map[string]bool {
	out := map[string]bool{}
	for _, d := range w.Drafts {
		if d.ClosedAt.IsZero() && d.HeadSHA != "" {
			out[d.HeadSHA] = true
		}
	}
	for name, b := range w.Bases {
		if b.Tip != "" && w.baseChecked(name, nil) {
			out[b.Tip] = true
		}
	}
	return out
}

// watchState is what serve holds in memory of one store's [nsWatched]: the
// repositories' locks, see [updateWatched], and the index of the commits each record
// watches and of the repositories with an open pull request watched, see [watchedSha]
// and [watchedOpen].
//
// saveMu orders each save of a record with each drop: a drop moves on the repository's
// generation, or the store's epoch for a drop of the whole namespace, and a save of a
// record read before then is not made, so a drop is never undone. The index, under
// mu, is built from the store at its first use, while the index's lock is held, so a
// save or a drop made meanwhile changes it after.
type watchState struct {
	locks sync.Map // collection key -> *sync.Mutex

	saveMu sync.Mutex
	epoch  uint64
	gens   map[string]uint64

	mu    sync.RWMutex
	built bool
	index map[string]map[string]bool
	open  map[string]bool
}

// watchStates are the stores' [watchState]s, by store, so a store opened again, as at a
// start, builds its index again from what it holds.
var watchStates sync.Map // *store.Store -> *watchState

// watchStateOf is st's [watchState].
func watchStateOf(st *store.Store) *watchState {
	if s, ok := watchStates.Load(st); ok {
		return s.(*watchState)
	}
	s, _ := watchStates.LoadOrStore(st, &watchState{gens: map[string]uint64{}})
	return s.(*watchState)
}

// generation is the repository's generation and the store's epoch, which a drop moves
// on.
func (s *watchState) generation(key string) (uint64, uint64) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	return s.epoch, s.gens[key]
}

// indexAdd adds shas to the repository's commits in the index, and marks it as having
// an open pull request when open, when the index is built.
func (s *watchState) indexAdd(key string, shas map[string]bool, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.built {
		return
	}
	if s.index[key] == nil {
		s.index[key] = map[string]bool{}
	}
	for sha := range shas {
		s.index[key][sha] = true
	}
	if open {
		s.open[key] = true
	}
}

// indexSet makes shas the repository's commits in the index, and open whether it has
// an open pull request, when the index is built; none drops the repository from it.
func (s *watchState) indexSet(key string, shas map[string]bool, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.built {
		return
	}
	if open {
		s.open[key] = true
	} else {
		delete(s.open, key)
	}
	if len(shas) == 0 {
		delete(s.index, key)
		return
	}
	s.index[key] = shas
}

// loadWatched is the record of the repository key, empty when the store holds none.
func loadWatched(st *store.Store, key string) (*watched, error) {
	w := &watched{}
	b, err := st.Get(nsWatched, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, w); err != nil {
			return nil, errors.New("the store's entry for a watched repository is not one")
		}
	}
	if w.Drafts == nil {
		w.Drafts = map[int]*watchedDraft{}
	}
	if w.Bases == nil {
		w.Bases = map[string]*watchedBase{}
	}
	for n, d := range w.Drafts {
		if d == nil {
			delete(w.Drafts, n)
		}
	}
	for name, b := range w.Bases {
		if b == nil {
			delete(w.Bases, name)
		}
	}
	return w, nil
}

// updateWatched reads the record of the collection ref, calls fn with it, drops what
// [watched.prune] drops at now with the events that then wait in the outbox, and keeps
// the result, or drops the record when it holds
// nothing. An error of fn keeps nothing and is returned. It holds the repository's lock
// throughout, so two changes of one record never interleave: fn reads, decides and
// writes with no request sent and no other lock taken. A record that a drop removed
// while fn ran, see [dropWatched], is not kept again.
func updateWatched(st *store.Store, ref string, now time.Time, fn func(*watched) error) error {
	key := collectionKey(ref)
	s := watchStateOf(st)
	l, _ := s.locks.LoadOrStore(key, &sync.Mutex{})
	lock := l.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	epoch, gen := s.generation(key)
	w, err := loadWatched(st, key)
	if err != nil {
		return err
	}
	if err := fn(w); err != nil {
		return err
	}
	// The outbox is read after fn, which may have queued events.
	pulls, bases, err := waitingOf(st, ref)
	if err != nil {
		return err
	}
	w.prune(now, pulls, bases)
	ttl, keep := w.keptFor(now, pulls, bases)
	var b []byte
	if keep {
		if b, err = json.Marshal(w); err != nil {
			return err
		}
	}
	shas, open := w.shas(), w.hasOpen()
	// A commit is in the index before the record that holds it is saved, so a delivery
	// for it is never dropped; one the record no longer holds leaves after.
	s.indexAdd(key, shas, open)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if s.epoch != epoch || s.gens[key] != gen {
		s.indexSet(key, nil, false)
		return nil
	}
	if keep {
		err = st.Put(nsWatched, key, b, ttl)
	} else {
		err = st.Delete(nsWatched, key)
	}
	if err != nil {
		return err
	}
	s.indexSet(key, shas, open)
	return nil
}

// dropWatched drops the record of the collection ref and its commits from the index.
// It takes no repository's lock: a change of the record under way is not kept, see
// [updateWatched].
func dropWatched(st *store.Store, ref string) error {
	key := collectionKey(ref)
	s := watchStateOf(st)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.gens[key]++
	if err := st.Delete(nsWatched, key); err != nil {
		return err
	}
	s.indexSet(key, nil, false)
	return nil
}

// dropAllWatched calls drop, which says whether it dropped the whole namespace
// [nsWatched], as [store.Store.SetOwner] does, holding the save lock, and when it did,
// forgets the index, which its next use builds again, and leaves unkept each change of
// a record under way.
func dropAllWatched(st *store.Store, drop func() (bool, error)) error {
	s := watchStateOf(st)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	dropped, err := drop()
	if !dropped {
		return err
	}
	s.epoch++
	s.mu.Lock()
	s.built, s.index, s.open = false, nil, nil
	s.mu.Unlock()
	return err
}

// buildIndex reads every record of the store into the index, unless it is built,
// holding the index's lock. A record that does not read is left out.
func (s *watchState) buildIndex(st *store.Store) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.built {
		return nil
	}
	index, open := map[string]map[string]bool{}, map[string]bool{}
	err := st.Each(nsWatched, func(key string, v []byte) error {
		var w watched
		if json.Unmarshal(v, &w) != nil {
			return nil
		}
		if shas := w.shas(); len(shas) > 0 {
			index[key] = shas
		}
		if w.hasOpen() {
			open[key] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.built, s.index, s.open = true, index, open
	return nil
}

// watchedSha is whether the commit sha is the head of an open pull request watched in
// the repository of the collection ref, or the tip of one of their bases, from memory:
// a delivery about a commit that is neither is dropped, unless [watchedOpen]. It is
// true when the index cannot be built from the store, so no delivery is dropped then.
func watchedSha(st *store.Store, ref, sha string) bool {
	return watchStateOf(st).lookup(st, func(s *watchState) bool { return s.index[collectionKey(ref)][sha] })
}

// watchedOpen is whether an open pull request that a change_request entry opened is
// watched in the repository of the collection ref, from memory, as [watchedSha] reads
// it.
func watchedOpen(st *store.Store, ref string) bool {
	return watchStateOf(st).lookup(st, func(s *watchState) bool { return s.open[collectionKey(ref)] })
}

// lookup is what found says of the index, read under its lock once the index is built,
// or true when the index cannot be built.
func (s *watchState) lookup(st *store.Store, found func(*watchState) bool) bool {
	s.mu.RLock()
	built, ok := s.built, found(s)
	s.mu.RUnlock()
	if built {
		return ok
	}
	if s.buildIndex(st) != nil {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return found(s)
}

// watchedSubject is what the events about the pull request number of the collection
// ref name: the newest change_request_id applied to it and that entry's target, or
// both empty for a person's pull request, see [watchedDraft.byRun]. ok is false when
// serve watches no such pull request.
func watchedSubject(st *store.Store, ref string, number int) (changeRequestID string, target contracts.Target, ok bool, err error) {
	w, err := loadWatched(st, collectionKey(ref))
	if err != nil {
		return "", contracts.Target{}, false, err
	}
	d := w.Drafts[number]
	if d == nil {
		return "", contracts.Target{}, false, nil
	}
	if d.Person {
		return "", contracts.Target{}, true, nil
	}
	return d.ChangeRequestID, d.Target, true, nil
}

// baseChecked is whether serve reads the checks of the base branch name, for its
// change.base_failed: an open pull request that a change_request entry opened goes into
// it, or a change.base_failed of it is held, see [conditionHeld], with the states of
// its events that wait in the outbox, states. A base that only people's pull requests
// go into has its tip read alone.
func (w *watched) baseChecked(name string, states map[string]string) bool {
	if b := w.Bases[name]; b != nil && conditionHeld(b.Open, states) {
		return true
	}
	for _, d := range w.Drafts {
		if d.ClosedAt.IsZero() && d.byRun() && d.BaseBranch == name {
			return true
		}
	}
	return false
}

// watchSeen records as watched each pull request of pulls, which Qory Apiary took in
// changes seen in the repository of the collection ref, reached through the
// installation, unless the App's bot opened it, see [github.SeenPull.ByApp], or the
// record has it: a pull request a change_request entry opened keeps its subject, and
// one watched already stays as it is. It returns the numbers it added. A pull request
// added has the head commit and the branches GitHub returned, and no read time, so the
// next read is applied; its comments are read and sent from now, see
// [watchedDraft.CommentsFrom].
func watchSeen(st *store.Store, now time.Time, ref string, installation int64, pulls []github.SeenPull) ([]int, error) {
	var added []int
	err := updateWatched(st, ref, now, func(w *watched) error {
		added = nil
		for _, p := range pulls {
			n := p.Pull.Number
			if p.ByApp || w.Drafts[n] != nil || p.Pull.State != "open" {
				continue
			}
			d := &watchedDraft{Installation: installation, BaseBranch: p.Pull.BaseRef, HeadSHA: p.Pull.HeadSHA, Person: true}
			// GitHub's times are whole seconds.
			d.CommentsFrom = now.UTC().Truncate(time.Second)
			d.CommentsSince = d.CommentsFrom
			if !p.Fork {
				d.HeadBranch = p.Pull.HeadRef
			}
			w.Drafts[n] = d
			added = append(added, n)
		}
		return nil
	})
	return added, err
}

// watchDraft records the pull request got, which the change_request entry ch opened,
// updated or kept with the data data, through the installation, as watched. The
// entry's change_request_id and target replace those kept: the change feed applies the
// change_request entries of one target in their order, see [notDone.waits], so the last
// one applied is the newest. A pull request GitHub returned open is no longer closed.
// The head commit GitHub returned replaces the one kept, so a pull request is watched by
// its head at once, and now, when the answer was read, becomes its read time, so a read
// that began before is not applied, see [watchReads.At]; with none returned, or with a
// read applied that began after now, the head and the read time kept stay. What Qory
// Apiary took as open and the comments' state stay as kept. got is a pull request that
// the App opened, see [github.Client.SubmitDraft], never a person's.
func watchDraft(st *store.Store, now time.Time, ch contracts.Change, installation int64, data github.PullRequestData, got github.DraftResult) error {
	target := *ch.Target
	if target.Address != nil {
		address := *target.Address
		target.Address = &address
	}
	return updateWatched(st, target.Collection, now, func(w *watched) error {
		d := w.Drafts[got.Number]
		if d == nil {
			d = &watchedDraft{}
			w.Drafts[got.Number] = d
		}
		d.ChangeRequestID, d.Target = ch.ChangeRequestID, target
		d.Installation = installation
		d.HeadBranch, d.BaseBranch = data.Branch, data.BaseBranch
		if got.HeadSHA != "" && !d.ReadAt.After(now) {
			d.HeadSHA, d.ReadAt = got.HeadSHA, now
		}
		if got.State == github.DraftStateDraft || got.State == github.DraftStateOpen {
			d.ClosedAt = time.Time{}
		}
		return nil
	})
}
