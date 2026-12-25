package serve

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github"
	"github.com/qoryai/qory-github/internal/store"
)

// testChangeID3 is a third version's change_request_id.
const testChangeID3 = "av_0000000000000003"

// stateDir is a state directory the store makes 0700, in a new temporary directory.
func stateDir(t *testing.T) string { return filepath.Join(t.TempDir(), "state") }

// watchedDraftOf is the pull request number of the collection ref as the store's record
// has it, or nil.
func watchedDraftOf(t *testing.T, st *store.Store, ref string, number int) *watchedDraft {
	t.Helper()
	w, err := loadWatched(st, collectionKey(ref))
	if err != nil {
		t.Fatal(err)
	}
	return w.Drafts[number]
}

// watchedThere is whether the store holds a record for the collection ref.
func watchedThere(t *testing.T, st *store.Store, ref string) bool {
	t.Helper()
	ok, err := present(st.Get(nsWatched, collectionKey(ref)))
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// seedWatched keeps a record of the collection ref with the open pull request 1, its
// head at sha(5) into main, whose tip is sha(6).
func seedWatched(t *testing.T, st *store.Store, ref string) {
	t.Helper()
	err := updateWatched(st, ref, time.Now(), func(w *watched) error {
		w.Drafts[1] = &watchedDraft{ChangeRequestID: testChangeID, Target: contracts.Target{Collection: ref}, Installation: 42, HeadBranch: testBranch, BaseBranch: "main", HeadSHA: sha(5)}
		w.Bases["main"] = &watchedBase{Tip: sha(6)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestEachActionOfAChangeRequestWatchesItsPullRequest applies three versions to one pull
// request: created, updated, then kept. After each, the record has the pull request
// with the newest version's change_request_id and target, the installation and the
// branches, and the lookup for an event returns them; another number is not found.
func TestEachActionOfAChangeRequestWatchesItsPullRequest(t *testing.T) {
	w := newChangeWired(t)
	versions := []struct {
		entry  contracts.Change
		action string
	}{
		{changeOf(testChangeID, testTitle, "First text.", targetOf("acme/widgets", 1, openDraft)), "created"},
		{previously(changeOf(testChangeID2, testTitle, "Second text.", targetOf("acme/widgets", 2, update(1))), testTitle), "updated"},
		{previously(changeOf(testChangeID3, testTitle, "Second text.", targetOf("acme/widgets", 2, update(1))), testTitle), "kept"},
	}
	for _, v := range versions {
		w.apiary.add(v.entry)
		w.stepOK(t)
		if d := w.apiary.draftsReplied()["acme/widgets"]; d == nil || d.Action != v.action {
			t.Fatalf("the draft replied is %+v, want the action %s", d, v.action)
		}
		d := watchedDraftOf(t, w.st, widgetsRef, 1)
		if d == nil || d.ChangeRequestID != v.entry.ChangeRequestID || !reflect.DeepEqual(d.Target, *v.entry.Target) || d.Installation != 42 || d.HeadBranch != testBranch || d.BaseBranch != "main" || d.HeadSHA != "" || !d.ClosedAt.IsZero() {
			t.Errorf("after %s the record is %+v", v.action, d)
		}
		id, target, ok, err := watchedSubject(w.st, widgetsRef, 1)
		if err != nil || !ok || id != v.entry.ChangeRequestID || !reflect.DeepEqual(target, *v.entry.Target) {
			t.Errorf("after %s the subject is %s %+v %v %v", v.action, id, target, ok, err)
		}
	}
	if _, _, ok, err := watchedSubject(w.st, widgetsRef, 2); ok || err != nil {
		t.Errorf("the pull request 2 is found: %v %v", ok, err)
	}
	if _, _, ok, err := watchedSubject(w.st, gadgetsRef, 1); ok || err != nil {
		t.Errorf("a repository with no record has a pull request: %v %v", ok, err)
	}
}

// TestARefreshKeepsTheStateOfThePullRequest records a new version of a watched pull
// request: the id and the target are the new entry's, and the head commit, what Qory
// Apiary took as open, the comments' state and the base stay. A pull request GitHub
// returns open is no longer closed; one it returns merged keeps its closed_at.
func TestARefreshKeepsTheStateOfThePullRequest(t *testing.T) {
	st := openStore(t, stateDir(t))
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	err := updateWatched(st, widgetsRef, now, func(w *watched) error {
		d := &watchedDraft{ChangeRequestID: testChangeID, Target: contracts.Target{Collection: widgetsRef}, Installation: 42, HeadBranch: testBranch, BaseBranch: "main", HeadSHA: sha(5), CommentsSince: since, Seen: map[string]int64{"IC_1": since.Unix()}}
		d.took("change.conflicted", "open", sha(5)+"/"+sha(6))
		d.took("change.checks_failed", "open", sha(5))
		d.took("change.checks_failed", "cleared", sha(5))
		w.Drafts[1] = d
		w.Bases["main"] = &watchedBase{Tip: sha(6), Open: []string{sha(6)}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := changeOf(testChangeID2, testTitle, "Text.", targetOf("acme/widgets", 2, update(1)))
	data, err := github.ParsePullRequestData(entry.Data)
	if err != nil {
		t.Fatal(err)
	}
	if err := watchDraft(st, now, entry, 42, data, github.DraftResult{Number: 1, State: github.DraftStateDraft, Action: github.DraftUpdated}); err != nil {
		t.Fatal(err)
	}
	d := watchedDraftOf(t, st, widgetsRef, 1)
	want := &watchedDraft{ChangeRequestID: testChangeID2, Target: *entry.Target, Installation: 42, HeadBranch: testBranch, BaseBranch: "main", HeadSHA: sha(5),
		Open: map[string][]string{"change.conflicted": {sha(5) + "/" + sha(6)}}, CommentsSince: since, Seen: map[string]int64{"IC_1": since.Unix()}}
	if !reflect.DeepEqual(d, want) {
		t.Errorf("the record is %+v, want %+v", d, want)
	}
	w, _ := loadWatched(st, widgetsRef)
	if b := w.Bases["main"]; b == nil || !reflect.DeepEqual(*b, watchedBase{Tip: sha(6), Open: []string{sha(6)}}) {
		t.Errorf("the base is %+v", b)
	}

	closed := now.Add(-time.Minute)
	updateWatched(st, widgetsRef, now, func(w *watched) error { w.Drafts[1].ClosedAt = closed; return nil })
	watchDraft(st, now, entry, 42, data, github.DraftResult{Number: 1, State: github.DraftStateMerged, Action: github.DraftKept})
	if d := watchedDraftOf(t, st, widgetsRef, 1); d == nil || !d.ClosedAt.Equal(closed) {
		t.Errorf("a merged pull request is %+v", d)
	}
	watchDraft(st, now, entry, 42, data, github.DraftResult{Number: 1, State: github.DraftStateOpen, Action: github.DraftKept})
	if d := watchedDraftOf(t, st, widgetsRef, 1); d == nil || !d.ClosedAt.IsZero() {
		t.Errorf("a pull request open again is %+v", d)
	}
}

// TestARecordWithTheOldUpToDateFieldsLoads loads a record whose base still has the
// up_to_date and up_to_date_read_at fields that an earlier version kept: they are left
// out, the rest of the base loads, and the next save drops them.
func TestARecordWithTheOldUpToDateFieldsLoads(t *testing.T) {
	st := openStore(t, stateDir(t))
	old := `{"drafts":{"1":{"change_request_id":"` + testChangeID + `","target":{"collection":"` + widgetsRef + `"},"installation":42,"head_branch":"` + testBranch + `","base_branch":"main","head_sha":"` + sha(5) + `"}},` +
		`"bases":{"main":{"tip":"` + sha(6) + `","open":["` + sha(6) + `"],"up_to_date":true,"up_to_date_read_at":"2026-12-01T09:00:00Z"}}}`
	if err := st.Put(nsWatched, collectionKey(widgetsRef), []byte(old), 0); err != nil {
		t.Fatal(err)
	}
	w, err := loadWatched(st, collectionKey(widgetsRef))
	if err != nil {
		t.Fatal(err)
	}
	if b := w.Bases["main"]; b == nil || !reflect.DeepEqual(*b, watchedBase{Tip: sha(6), Open: []string{sha(6)}}) || w.Drafts[1] == nil {
		t.Fatalf("the record is %+v, the base %+v", w, b)
	}
	if err := updateWatched(st, widgetsRef, time.Now(), func(*watched) error { return nil }); err != nil {
		t.Fatal(err)
	}
	saved, err := st.Get(nsWatched, collectionKey(widgetsRef))
	if err != nil || strings.Contains(string(saved), "up_to_date") || !strings.Contains(string(saved), sha(6)) {
		t.Errorf("saved %s, %v", saved, err)
	}
}

// TestTheIndexFollowsTheRecordsAndAStart: a head and a base tip are watched once a
// record holds them, in that repository alone; a new head replaces the old one; a
// closed pull request's head is not watched, its base's tip while the base has an open
// change.base_failed; and a store opened again builds the index from what it holds.
func TestTheIndexFollowsTheRecordsAndAStart(t *testing.T) {
	dir := stateDir(t)
	st, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if watchedSha(st, widgetsRef, sha(5)) {
		t.Error("an empty store watches a commit")
	}
	seedWatched(t, st, widgetsRef)
	if !watchedSha(st, widgetsRef, sha(5)) || !watchedSha(st, widgetsRef, sha(6)) {
		t.Error("the head or the base tip is not watched")
	}
	if watchedSha(st, gadgetsRef, sha(5)) || watchedSha(st, widgetsRef, sha(7)) {
		t.Error("another repository or another commit is watched")
	}
	now := time.Now()
	updateWatched(st, widgetsRef, now, func(w *watched) error { w.Drafts[1].HeadSHA = sha(7); return nil })
	if watchedSha(st, widgetsRef, sha(5)) || !watchedSha(st, widgetsRef, sha(7)) {
		t.Error("the new head does not replace the old one")
	}
	updateWatched(st, widgetsRef, now, func(w *watched) error {
		w.Drafts[1].ClosedAt = now
		w.Bases["main"].Open = []string{sha(6)}
		return nil
	})
	if watchedSha(st, widgetsRef, sha(7)) || !watchedSha(st, widgetsRef, sha(6)) {
		t.Error("a closed pull request's head is watched, or the failing base's tip is not")
	}
	st.Close()
	st = openStore(t, dir)
	if watchedSha(st, widgetsRef, sha(7)) || !watchedSha(st, widgetsRef, sha(6)) {
		t.Error("the index built at the start differs")
	}
	updateWatched(st, widgetsRef, now, func(w *watched) error { w.Drafts[1].ClosedAt = time.Time{}; return nil })
	if !watchedSha(st, widgetsRef, sha(7)) {
		t.Error("an update after the start does not change the index")
	}
}

// TestDropsDropTheWatchRecord: an unlinked collection, by the change feed or by Qory
// Apiary's answer, a dropped installation and a new adapter record each drop the
// record and its commits from the index. An unlink that a later link stops keeps it,
// and an update under way when the record is dropped does not keep it again.
func TestDropsDropTheWatchRecord(t *testing.T) {
	gone := func(t *testing.T, st *store.Store) {
		t.Helper()
		if watchedThere(t, st, widgetsRef) || watchedSha(st, widgetsRef, sha(5)) {
			t.Error("the record or its index is left")
		}
		if _, _, ok, _ := watchedSubject(st, widgetsRef, 1); ok {
			t.Error("the pull request is found")
		}
	}
	t.Run("the feed unlinks", func(t *testing.T) {
		st := openStore(t, stateDir(t))
		seedWatched(t, st, widgetsRef)
		if err := unlinkCollection(st, widgetsRef); err != nil {
			t.Fatal(err)
		}
		gone(t, st)
	})
	t.Run("Qory Apiary answers not linked", func(t *testing.T) {
		st := openStore(t, stateDir(t))
		began := linkMoment()
		seedWatched(t, st, widgetsRef)
		if ok, err := unlinkSince(st, widgetsRef, began); !ok || err != nil {
			t.Fatal(ok, err)
		}
		gone(t, st)
	})
	t.Run("a link after the request keeps it", func(t *testing.T) {
		st := openStore(t, stateDir(t))
		began := linkMoment()
		seedWatched(t, st, widgetsRef)
		if err := linkCollection(st, widgetsRef); err != nil {
			t.Fatal(err)
		}
		if ok, err := unlinkSince(st, widgetsRef, began); ok || err != nil {
			t.Fatal(ok, err)
		}
		if !watchedThere(t, st, widgetsRef) || !watchedSha(st, widgetsRef, sha(5)) {
			t.Error("the record is dropped")
		}
	})
	t.Run("the installation is dropped", func(t *testing.T) {
		st := openStore(t, stateDir(t))
		if err := setReach(st, widgetsRef, 42); err != nil {
			t.Fatal(err)
		}
		seedWatched(t, st, widgetsRef)
		seedWatched(t, st, gadgetsRef)
		if !watchedSha(st, widgetsRef, sha(5)) {
			t.Fatal("the head is not watched")
		}
		if err := dropInstallation(st, 42); err != nil {
			t.Fatal(err)
		}
		gone(t, st)
		if !watchedThere(t, st, gadgetsRef) || !watchedSha(st, gadgetsRef, sha(5)) {
			t.Error("a repository the installation does not reach lost its record")
		}
	})
	t.Run("the repository is dropped", func(t *testing.T) {
		w := newChangeWired(t)
		seedWatched(t, w.st, widgetsRef)
		seedWatched(t, w.st, gadgetsRef)
		if !watchedSha(w.st, widgetsRef, sha(5)) {
			t.Fatal("the head is not watched")
		}
		if _, err := w.adapter.dropRepository(context.Background(), widgetsRef, 42); err != nil {
			t.Fatal(err)
		}
		gone(t, w.st)
		if !watchedThere(t, w.st, gadgetsRef) || !watchedSha(w.st, gadgetsRef, sha(5)) {
			t.Error("another repository lost its record")
		}
	})
	t.Run("the repository is dropped as the feed links it", func(t *testing.T) {
		w := newChangeWired(t)
		if err := grantedLink(w.st, 42, testConnection, linkLive); err != nil {
			t.Fatal(err)
		}
		seedWatched(t, w.st, widgetsRef)
		if !watchedSha(w.st, widgetsRef, sha(5)) {
			t.Fatal("the head is not watched")
		}
		w.apiary.refuse = func(route string, _ int) (int, string) {
			if route == routeDisconnect {
				linkCollection(w.st, widgetsRef)
			}
			return 0, ""
		}
		if _, err := w.adapter.dropRepository(context.Background(), widgetsRef, 42); err != nil {
			t.Fatal(err)
		}
		if ok, _ := collectionLinked(w.st, widgetsRef); !ok {
			t.Fatal("the link stored during the drop is dropped")
		}
		gone(t, w.st)
	})
	t.Run("another adapter record", func(t *testing.T) {
		st := openStore(t, stateDir(t))
		if err := ownState(st, testAdapterID, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		seedWatched(t, st, widgetsRef)
		if err := ownState(st, testAdapterID, slog.New(slog.DiscardHandler)); err != nil || !watchedSha(st, widgetsRef, sha(5)) {
			t.Fatalf("the same record drops the index: %v", err)
		}
		out := newOutbox(st, nil, func() string { return testSlug })
		if err := out.queue(eventEntry{Repository: widgetsRef, Number: 1, Kind: "change.conflicted", Key: sha(5) + "/" + sha(6), State: "open", Summary: "A summary."}); err != nil {
			t.Fatal(err)
		}
		if err := ownState(st, otherAdapterID, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		gone(t, st)
		if waiting, _, err := out.waiting(); err != nil || len(waiting) != 0 {
			t.Errorf("events of the old record wait: %v, %v", waiting, err)
		}
	})
	t.Run("a drop during an update", func(t *testing.T) {
		st := openStore(t, stateDir(t))
		seedWatched(t, st, widgetsRef)
		err := updateWatched(st, widgetsRef, time.Now(), func(w *watched) error {
			w.Drafts[1].HeadSHA = sha(8)
			return dropWatched(st, widgetsRef)
		})
		if err != nil {
			t.Fatal(err)
		}
		gone(t, st)
		if watchedSha(st, widgetsRef, sha(8)) {
			t.Error("the update's head is watched")
		}
	})
}

// TestClosedPullRequestsArePrunedAfter30Days: an update drops a pull request closed 30
// days before and the base no open pull request goes into, and keeps one closed less
// long; a record whose pull requests are all closed expires 30 days after the newest
// closed_at, and the store's sweep drops it. Qory Apiary took the end of each pull
// request: change.accepted or change.closed.
func TestClosedPullRequestsArePrunedAfter30Days(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var clock atomic.Pointer[time.Time]
	clock.Store(&now)
	st, err := store.Open(stateDir(t), store.Options{Now: func() time.Time { return *clock.Load() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	err = updateWatched(st, widgetsRef, now, func(w *watched) error {
		w.Drafts[1] = &watchedDraft{ChangeRequestID: testChangeID, BaseBranch: "release", ClosedAt: now.Add(-closedKept), Open: map[string][]string{contracts.EventChangeAccepted: {sha(9)}}}
		w.Drafts[2] = &watchedDraft{ChangeRequestID: testChangeID2, BaseBranch: "main", ClosedAt: now.Add(-closedKept + time.Hour), Open: map[string][]string{contracts.EventChangeClosed: {sha(8)}}}
		w.Drafts[3] = &watchedDraft{ChangeRequestID: testChangeID3, BaseBranch: "main"}
		w.Bases["release"] = &watchedBase{Tip: sha(1)}
		w.Bases["main"] = &watchedBase{Tip: sha(2)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	w, _ := loadWatched(st, widgetsRef)
	if len(w.Drafts) != 2 || w.Drafts[1] != nil || w.Bases["release"] != nil || w.Bases["main"] == nil {
		t.Fatalf("the record is %+v", w)
	}
	// The last open pull request closes: the record expires 30 days after.
	closed := now.Add(time.Minute)
	updateWatched(st, widgetsRef, now, func(w *watched) error {
		w.Drafts[3].ClosedAt, w.Drafts[3].Refused = closed, map[string]string{contracts.EventChangeClosed: sha(7)}
		return nil
	})
	later := closed.Add(closedKept - time.Second)
	clock.Store(&later)
	if _, err := st.Sweep(); err != nil || !watchedThere(t, st, widgetsRef) {
		t.Fatalf("the record expired early: %v", err)
	}
	later = closed.Add(closedKept)
	clock.Store(&later)
	if _, err := st.Sweep(); err != nil || watchedThere(t, st, widgetsRef) {
		t.Fatalf("the record did not expire: %v", err)
	}
	// A record left with nothing is not kept.
	seedWatched(t, st, gadgetsRef)
	updateWatched(st, gadgetsRef, later, func(w *watched) error { clear(w.Drafts); return nil })
	if watchedThere(t, st, gadgetsRef) {
		t.Error("an empty record is kept")
	}
}

// TestUpdatesOfOneRepositoryAreSerialised runs two goroutines that each change one
// record many times: no change is lost, and fn never runs twice at once for one
// repository. A failing fn keeps nothing.
func TestUpdatesOfOneRepositoryAreSerialised(t *testing.T) {
	st := openStore(t, stateDir(t))
	seedWatched(t, st, widgetsRef)
	const each = 50
	var running atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for range each {
				err := updateWatched(st, widgetsRef, time.Now(), func(w *watched) error {
					if running.Add(1) != 1 {
						t.Error("two updates of one repository run at once")
					}
					defer running.Add(-1)
					d := w.Drafts[1]
					if d.Seen == nil {
						d.Seen = map[string]int64{}
					}
					d.Seen["count"]++
					return nil
				})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if d := watchedDraftOf(t, st, widgetsRef, 1); d == nil || d.Seen["count"] != 2*each {
		t.Errorf("the count is %v, want %d", d, 2*each)
	}
	failed := errors.New("failed")
	err := updateWatched(st, widgetsRef, time.Now(), func(w *watched) error {
		w.Drafts[1].HeadSHA = sha(9)
		return failed
	})
	if !errors.Is(err, failed) || watchedDraftOf(t, st, widgetsRef, 1).HeadSHA != sha(5) || watchedSha(st, widgetsRef, sha(9)) {
		t.Errorf("a failing update kept its change: %v", err)
	}
}
