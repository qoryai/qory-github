package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qoryai/integrations/contracts"
	"github.com/qoryai/qory-github/internal/store"
)

const (
	lineCopyFails = "copying the state to state_copy_dir failed, and is tried again every 5 minutes"
	lineCopyWorks = "copying the state to state_copy_dir works again"
)

// copyDir is an empty folder for state_copy_dir. A write under way when serve stops may
// still end in it, so its removal is tried until it is gone.
func copyDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "state-copy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		eventually(t, "the folder of the copy removed", func() bool { return os.RemoveAll(dir) == nil })
	})
	return dir
}

// stateFile is the store's file in dir.
func stateFile(dir string) string { return filepath.Join(dir, store.FileName) }

// hasFile is whether there is a file at path.
func hasFile(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// restoreCopy puts the copy in from into a new state directory, and returns it.
func restoreCopy(t *testing.T, from string) string {
	t.Helper()
	b, err := os.ReadFile(stateFile(from))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, stateFile(dir), string(b), 0o600)
	return dir
}

// cursorIn is the change feed's cursor in the copy in dir, or nothing.
func cursorIn(t *testing.T, dir string) string {
	t.Helper()
	if !hasFile(stateFile(dir)) {
		return ""
	}
	st := openStore(t, restoreCopy(t, dir))
	defer st.Close()
	b, _ := st.Get(nsAdapter, keyCursor)
	return string(b)
}

// TestServeStartsFromTheCopyOfItsState runs serve with state_copy_dir while webhooks
// arrive, then starts it on an empty state directory with the copy put there, with the
// key kept apart or with a new key of the same adapter: the installation is still
// linked, without a connect, and the feed is read from where the copy was.
func TestServeStartsFromTheCopyOfItsState(t *testing.T) {
	for _, newKeyToo := range []bool{false, true} {
		t.Run(fmt.Sprintf("a new key %v", newKeyToo), func(t *testing.T) {
			e := newEnrolEnv(t)
			old := e.enrolled()
			st := openStore(t, e.settings.StateDir)
			if err := grantedLink(st, 42, testConnection, linkLive); err != nil {
				t.Fatal(err)
			}
			st.Close()
			e.apiary.grant("42", testConnection)
			e.apiary.add(contracts.Change{Kind: contracts.ChangeCollection, CollectionRef: refOf("acme/widgets"), Status: "linked"})
			s := e.settings
			s.StateCopyDir = copyDir(t)
			opts := e.opts()
			opts.copyEvery = 5 * time.Millisecond
			hs := &Handlers{}
			hs.HandleFunc("issues", func(context.Context, Delivery) error { return nil })
			opts.Handlers = hs
			addr, _, stop := runWith(t, s, opts)
			sent := 0
			eventually(t, "a copy with the feed's position", func() bool {
				sent++
				if code := postIssue(t, addr, sent, body1); code != http.StatusAccepted && code != http.StatusServiceUnavailable {
					t.Errorf("a webhook answered %d", code)
				}
				return cursorIn(t, s.StateCopyDir) == "c_1"
			})
			stop()
			if info, err := os.Lstat(stateFile(s.StateCopyDir)); err != nil || info.Mode() != 0o600 {
				t.Errorf("the copy: %v %v", info, err)
			}

			kept := stateBytes(t, s.StateDir)
			s.StateDir = restoreCopy(t, s.StateCopyDir)
			keyID := old.keyID
			if newKeyToo {
				keyID = "ak_fedcba9876543210"
				e.apiary.revoke(old.key.PublicKey())
				e.apiary.enrolKeyIDs = []string{keyID}
				e.writeCode(enrolCode(codeCore2, e.apiary.server))
			} else {
				writeFile(t, filepath.Join(s.StateDir, accessKeyFile), kept[accessKeyFile], 0o600)
				writeFile(t, filepath.Join(s.StateDir, enrolmentFile), kept[enrolmentFile], 0o600)
			}
			before := len(e.apiary.sent("GET " + routeChanges))
			_, _, stop = runWith(t, s, e.opts())
			eventually(t, "a read of the feed", func() bool { return len(e.apiary.sent("GET "+routeChanges)) > before })
			stop()
			if r := e.apiary.sent("GET " + routeChanges)[before]; !strings.Contains(r.target, "after=c_1") || r.keyID != keyID {
				t.Errorf("the first read of the feed: %s with %s", r.target, r.keyID)
			}
			st = openStore(t, s.StateDir)
			if ok, err := granted(st, 42, time.Now()); !ok || err != nil {
				t.Errorf("the installation is linked: %v %v", ok, err)
			}
		})
	}
}

// postIssue sends serve at addr the nth signed delivery of an issue, and returns the
// status.
func postIssue(t *testing.T, addr string, n int, body string) int {
	t.Helper()
	h := http.Header{"X-Github-Event": {"issues"}, "X-Github-Delivery": {fmt.Sprintf("72d3162e-cc78-11e3-81ab-%012d", n)}, "X-Hub-Signature-256": {sign(body)}}
	resp, _ := fetch(t, nil, http.MethodPost, addr, WebhookPath, strings.NewReader(body), h)
	return resp.StatusCode
}

// newState makes the state directory of s with a store in it.
func newState(t *testing.T, s Settings) {
	t.Helper()
	openStore(t, s.StateDir).Close()
}

// TestAStateCopyFolderThatHangsStopsNothing runs serve with a state_copy_dir whose every
// use hangs: it starts, takes webhooks that make the store grow, says once that the copy
// is not written, and stops. Once the folder works again, the copy is written.
func TestAStateCopyFolderThatHangsStopsNothing(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovers %v", recovers), func(t *testing.T) {
			s, _ := checkSettings(t, newAppGitHub(t), nil)
			newState(t, s)
			s.StateCopyDir = copyDir(t)
			hang := make(chan struct{})
			release := sync.OnceFunc(func() { close(hang) })
			t.Cleanup(release)
			hs := &Handlers{}
			hs.HandleFunc("issues", func(context.Context, Delivery) error { return nil })
			addr, log, stop := runWith(t, s, Options{Handlers: hs, feedSleep: shortSleep, copyEvery: 10 * time.Millisecond, copyDirBound: 10 * time.Millisecond, reachCopyDir: func() { <-hang }})
			eventually(t, "the line of the failed copy", func() bool { return strings.Contains(log.String(), lineCopyFails) })
			large := strings.Replace(body1, "{", `{"pad":"`+strings.Repeat("x", 1<<20)+`",`, 1)
			for n := range 8 {
				if code := postIssue(t, addr, n, large); code != http.StatusAccepted {
					t.Errorf("webhook %d answered %d", n, code)
				}
			}
			if n := strings.Count(log.String(), lineCopyFails); n != 1 || !strings.Contains(log.String(), "has not ended") || hasFile(stateFile(s.StateCopyDir)) {
				t.Errorf("%d lines: %s", n, log.String())
			}
			if recovers {
				release()
				eventually(t, "the copies work again", func() bool { return strings.Contains(log.String(), lineCopyWorks) })
				if !hasFile(stateFile(s.StateCopyDir)) {
					t.Error("no copy")
				}
			}
			began := time.Now()
			stop()
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("the stop took %s", took)
			}
		})
	}
}

// unreadableText is the error of a start whose state_copy_dir, the setting name, cannot
// be read because of cause.
func unreadableText(s Settings, name, cause string) string {
	return "Cannot read " + s.StateCopyDir + ", the folder of " + name + ": " + cause + ". It may have a copy of the state, so make it readable. Without " + name + ", serve starts with an empty state."
}

// TestAStartWithoutAStoreWaitsForNoFolderThatHangs checks a start whose state directory
// has no store and whose state_copy_dir hangs: a stop ends it without an error, and the
// bound ends it with one; neither makes a store.
func TestAStartWithoutAStoreWaitsForNoFolderThatHangs(t *testing.T) {
	s, _ := checkSettings(t, newAppGitHub(t), nil)
	s.StateCopyDir = copyDir(t)
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := Options{ProgramVersion: testVersion, copyDirBound: time.Minute, reachCopyDir: func() { cancel(); <-hang }}
	if err := Run(ctx, s, opts); err != nil {
		t.Errorf("stopped: %v", err)
	}
	opts.copyDirBound, opts.reachCopyDir = time.Millisecond, func() { <-hang }
	want := unreadableText(s, "state_copy_dir", "it did not answer within 10 seconds")
	bounded, cancelBounded := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelBounded()
	if err := Run(bounded, s, opts); err == nil || err.Error() != want {
		t.Errorf("err %v, want %s", err, want)
	}
	if hasFile(s.StateDir) {
		t.Error("the state directory was made")
	}
}

// TestAStateCopyThatFailsKeepsTheLastOne makes each write to state_copy_dir fail after
// one that worked: the copy stays as it was, one line says so however many fail, and one
// that copies work again, after which a new failure is said at once.
func TestAStateCopyThatFailsKeepsTheLastOne(t *testing.T) {
	s, _ := checkSettings(t, newAppGitHub(t), nil)
	s.StateCopyDir = copyDir(t)
	temp := filepath.Join(s.StateCopyDir, stateCopyTemp)
	// What a write cut short left, readable by all, is replaced.
	writeFile(t, temp, "half a copy", 0o644)
	var tries atomic.Int64
	_, log, _ := runWith(t, s, Options{feedSleep: shortSleep, copyEvery: 5 * time.Millisecond, reachCopyDir: func() { tries.Add(1) }})
	eventually(t, "a copy", func() bool { return hasFile(stateFile(s.StateCopyDir)) })
	if info, err := os.Lstat(stateFile(s.StateCopyDir)); err != nil || info.Mode() != 0o600 {
		t.Errorf("the copy: %v %v", info, err)
	}
	// A write slower than the short period here is said as a copy that failed too, so
	// the lines are compared from one moment to another.
	fails := func() int { return strings.Count(log.String(), lineCopyFails) }
	works := func() int { return strings.Count(log.String(), lineCopyWorks) }
	triesMore := func(n int64) {
		t.Helper()
		from := tries.Load()
		eventually(t, "more copies", func() bool { return tries.Load() >= from+n })
	}
	for range 2 {
		// A folder that is not empty at the new file's name cannot be replaced.
		eventually(t, "a folder in the new file's place", func() bool { return os.MkdirAll(filepath.Join(temp, "x"), 0o700) == nil })
		triesMore(3)
		last, err := os.ReadFile(stateFile(s.StateCopyDir))
		if err != nil {
			t.Fatal(err)
		}
		failed, worked := fails(), works()
		if failed != worked+1 {
			t.Errorf("%d copies failed and %d worked again: %s", failed, worked, log.String())
		}
		triesMore(5)
		if b, err := os.ReadFile(stateFile(s.StateCopyDir)); err != nil || string(b) != string(last) {
			t.Errorf("the last copy changed: %v", err)
		}
		if fails() != failed || works() != worked {
			t.Errorf("a line for each copy that fails: %s", log.String())
		}
		// serve may remove or write the new file at the same moment.
		eventually(t, "the folder removed", func() bool { return os.RemoveAll(temp) == nil })
		eventually(t, "the copies work again", func() bool { return works() > worked })
	}
}

// TestCopiesThatFailAreSaidOnceAnHour checks the lines of copies that fail for hours.
func TestCopiesThatFailAreSaidOnceAnHour(t *testing.T) {
	now := time.Now()
	var log syncBuffer
	c := &stateCopier{log: slog.New(slog.NewJSONHandler(&log, nil)), now: func() time.Time { return now }}
	for range 25 {
		c.failed(errors.New("no space left on device"))
		now = now.Add(stateCopyEvery)
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines: %s", len(lines), log.String())
	}
	for i, want := range []any{nil, 11.0, 11.0} {
		var line map[string]any
		json.Unmarshal([]byte(lines[i]), &line)
		if line["level"] != "ERROR" || line["msg"] != lineCopyFails || line["error"] != "no space left on device" || line["failed_dropped"] != want {
			t.Errorf("line %d: %s", i, lines[i])
		}
	}
}

// TestServeStartsWithoutAStoreOnlyWithNoCopy pins which state_copy_dir a start refuses,
// and that a start refused makes no store: without a store, one that has a copy or
// cannot be read; the state directory itself, by any path. A store file of 0 bytes is
// no store, and the copy stays as it was. A folder with a store beside it, or with
// nothing but what a write cut short left, is taken.
func TestServeStartsWithoutAStoreOnlyWithNoCopy(t *testing.T) {
	const same = "Set state_copy_dir to another folder than state_dir. In the same folder, a copy would replace the state in use."
	copyText := func(s Settings) string {
		return "Stop serve, then copy qory-github.db from " + s.StateCopyDir + " to " + s.StateDir + ". To start without it, move it out of " + s.StateCopyDir + "."
	}
	// emptyStore leaves what a restore cut short leaves: a store file of 0 bytes.
	emptyStore := func(t *testing.T, s *Settings) {
		if err := os.Mkdir(s.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, stateFile(s.StateDir), "", 0o600)
	}
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, s *Settings)
		want    func(s Settings) string
	}{
		"a copy": {func(t *testing.T, s *Settings) { writeFile(t, stateFile(s.StateCopyDir), "a copy", 0o600) }, copyText},
		"a copy and an empty store file": {func(t *testing.T, s *Settings) {
			emptyStore(t, s)
			writeFile(t, stateFile(s.StateCopyDir), "a copy", 0o600)
		}, copyText},
		"no folder": {func(_ *testing.T, s *Settings) { s.StateCopyDir = filepath.Join(s.StateCopyDir, "none") }, func(s Settings) string {
			return unreadableText(s, "state_copy_dir", "no such file or directory")
		}},
		"no folder, in the environment": {func(_ *testing.T, s *Settings) { s.StateCopyDir, s.env = filepath.Join(s.StateCopyDir, "none"), true }, func(s Settings) string {
			return unreadableText(s, "QORY_GITHUB_STATE_COPY_DIR", "no such file or directory")
		}},
		"the state directory": {func(t *testing.T, s *Settings) { newState(t, *s); s.StateCopyDir = s.StateDir }, func(Settings) string { return same }},
		"a link to the state directory": {func(t *testing.T, s *Settings) {
			newState(t, *s)
			s.StateCopyDir = filepath.Join(s.StateCopyDir, "link")
			if err := os.Symlink(s.StateDir, s.StateCopyDir); err != nil {
				t.Fatal(err)
			}
		}, func(Settings) string { return same }},
		"the state directory, in the environment": {func(t *testing.T, s *Settings) { newState(t, *s); s.StateCopyDir, s.env = s.StateDir, true }, func(Settings) string {
			return "Set QORY_GITHUB_STATE_COPY_DIR to another folder than QORY_GITHUB_STATE_DIR. In the same folder, a copy would replace the state in use."
		}},
		"an empty folder": {func(*testing.T, *Settings) {}, nil},
		"a write cut short": {func(t *testing.T, s *Settings) {
			writeFile(t, filepath.Join(s.StateCopyDir, stateCopyTemp), "half", 0o600)
		}, nil},
		"a store and a copy": {func(t *testing.T, s *Settings) {
			newState(t, *s)
			writeFile(t, stateFile(s.StateCopyDir), "a copy", 0o600)
		}, nil},
		"a store and no folder": {func(t *testing.T, s *Settings) {
			newState(t, *s)
			s.StateCopyDir = filepath.Join(s.StateCopyDir, "none")
		}, nil},
		"an empty store file and no copy": {emptyStore, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := checkSettings(t, newAppGitHub(t), nil)
			s.StateCopyDir = copyDir(t)
			tc.prepare(t, &s)
			had, _ := os.ReadFile(stateFile(s.StateDir))
			hadCopy, _ := os.ReadFile(stateFile(s.StateCopyDir))
			if tc.want == nil {
				_, _, stop := runWith(t, s, Options{feedSleep: shortSleep})
				stop()
				return
			}
			if _, err := refusedStart(t, s); err == nil || err.Error() != tc.want(s) {
				t.Errorf("err %v, want %s", err, tc.want(s))
			}
			if b, _ := os.ReadFile(stateFile(s.StateDir)); string(b) != string(had) {
				t.Error("a store was made")
			}
			if b, _ := os.ReadFile(stateFile(s.StateCopyDir)); string(b) != string(hadCopy) {
				t.Error("the copy was replaced")
			}
		})
	}
}

// TestStateCopyDirIsASettingThatMayBeLeftOut pins state_copy_dir in the file and in the
// environment, and that serve copies nothing without it.
func TestStateCopyDirIsASettingThatMayBeLeftOut(t *testing.T) {
	inFile := func(more string) (Settings, error) {
		return parseSettings([]byte(`{"listen":":8080","state_dir":"/d","apiary_url":"https://apiary.example.com","public_url":"https://github.example.com"` + more + `}`))
	}
	inEnv := func(v string) (Settings, error) {
		return ReadEnvironment(lookupIn(map[string]string{"QORY_GITHUB_LISTEN": ":8080", "QORY_GITHUB_STATE_DIR": "/d", "QORY_GITHUB_APIARY_URL": "https://apiary.example.com",
			"QORY_GITHUB_PUBLIC_URL": "https://github.example.com", "QORY_GITHUB_STATE_COPY_DIR": v}))
	}
	s, err := inFile(`,"state_copy_dir":"/copy"`)
	e, envErr := inEnv("/copy")
	if err != nil || envErr != nil || s.StateCopyDir != "/copy" || e.StateCopyDir != "/copy" {
		t.Errorf("%q %v, %q %v", s.StateCopyDir, err, e.StateCopyDir, envErr)
	}
	s, err = inFile("")
	e, envErr = inEnv("")
	if err != nil || envErr != nil || s.StateCopyDir != "" || e.StateCopyDir != "" {
		t.Errorf("left out: %q %v, %q %v", s.StateCopyDir, err, e.StateCopyDir, envErr)
	}
	if _, err := inFile(`,"state_copy_dir":7`); err == nil || err.Error() != "the settings are invalid: /state_copy_dir: is not a string that is not empty" {
		t.Errorf("a number: %v", err)
	}
	run, _ := checkSettings(t, newAppGitHub(t), nil)
	_, _, stop := runWith(t, run, Options{feedSleep: shortSleep, copyEvery: time.Millisecond, reachCopyDir: func() { t.Error("a copy without state_copy_dir") }})
	stop()
}
