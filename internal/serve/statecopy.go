package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/qoryai/qory-github/internal/store"
)

// stateCopyEvery is how often serve copies the store to state_copy_dir.
// stateCopyLogEvery is how often a line says that the copies fail, after the first
// failure's line. stateCopyDirBound is how long a start waits for the folder.
const (
	stateCopyEvery    = 5 * time.Minute
	stateCopyLogEvery = time.Hour
	stateCopyDirBound = 10 * time.Second
	// stateCopyTemp is the copy while it is written, in state_copy_dir.
	stateCopyTemp = store.FileName + ".tmp"
)

// stateCopier copies the store to dir, state_copy_dir, at start and then every period.
// Only the goroutine of a write touches dir, so a folder that hangs stops neither the
// store's writes nor serve's stop.
type stateCopier struct {
	store *store.Store
	dir   string
	every time.Duration
	log   *slog.Logger
	// reach is [Options.reachCopyDir].
	reach func()
	// failures holds back the lines of the copies that fail, nil while copies work.
	failures *throttle
	// now is the clock of failures, nil time.Now.
	now func() time.Time
}

// run copies the store until ctx is done. It never waits for a write under way: while
// one lasts, no other starts, and each period counts as a copy that failed.
func (c *stateCopier) run(ctx context.Context) {
	tick := time.NewTicker(c.every)
	defer tick.Stop()
	// written takes the result of the write under way, nil while there is none.
	var written chan error
	var began time.Time
	for {
		if written != nil {
			c.failed(fmt.Errorf("the write that began at %s has not ended", began.UTC().Format(time.RFC3339)))
		} else if b, err := c.store.Copy(); err != nil {
			c.failed(err)
		} else {
			result := make(chan error, 1)
			written, began = result, time.Now()
			go func() {
				if c.reach != nil {
					c.reach()
				}
				result <- writeStateCopy(c.dir, b)
			}()
		}
		for next := false; !next; {
			select {
			case <-ctx.Done():
				return
			case err := <-written:
				written = nil
				if err != nil {
					c.failed(err)
				} else {
					c.worked()
				}
			case <-tick.C:
				next = true
			}
		}
	}
}

// failed logs err at the first copy that fails, and then once each [stateCopyLogEvery]
// with how many failed since the line before.
func (c *stateCopier) failed(err error) {
	if c.failures == nil {
		c.failures = &throttle{every: stateCopyLogEvery, now: c.now}
	}
	ok, dropped := c.failures.allow()
	if !ok {
		return
	}
	attrs := []slog.Attr{slog.String("error", err.Error())}
	if dropped > 0 {
		attrs = append(attrs, slog.Int("failed_dropped", dropped))
	}
	c.log.LogAttrs(context.Background(), slog.LevelError, "copying the state to state_copy_dir failed, and is tried again every 5 minutes", attrs...)
}

// worked says that copies work again, after one that failed.
func (c *stateCopier) worked() {
	if c.failures != nil {
		c.failures = nil
		c.log.Info("copying the state to state_copy_dir works again")
	}
}

// writeStateCopy replaces the copy in dir with b. It writes a new file, 0600, and
// renames it into place, so a write that fails or is cut short leaves the copy before
// it, and what is left of the new file is removed by the next write.
func writeStateCopy(dir string, b []byte) error {
	temp := filepath.Join(dir, stateCopyTemp)
	if err := os.Remove(temp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeNew(temp, b, "the copy of the state"); err != nil {
		return err
	}
	if err := os.Rename(temp, filepath.Join(dir, store.FileName)); err != nil {
		os.Remove(temp)
		return err
	}
	syncDir(dir)
	return nil
}

// checkStateCopyDir refuses a state_copy_dir that is the state directory, where a copy
// would replace the store in use. When the state directory has no store, it also
// refuses a folder that has a copy, which the copy of a new store would replace, and
// one that cannot be read within [stateCopyDirBound], which may have a copy. A store
// file of 0 bytes, as a restore cut short leaves, is no store. It makes nothing. An
// error that ctx is done is ctx's.
func (s Settings) checkStateCopyDir(ctx context.Context, opts Options) error {
	if s.StateCopyDir == "" {
		return nil
	}
	info, err := os.Lstat(filepath.Join(s.StateDir, store.FileName))
	noStore := errors.Is(err, fs.ErrNotExist) || err == nil && info.Size() == 0
	src := source{s.env}
	unreadable := func(cause error) error {
		name := src.name("state_copy_dir")
		return fmt.Errorf("Cannot read %s, the folder of %s: %w. It may have a copy of the state, so make it readable. Without %s, serve starts with an empty state.", s.StateCopyDir, name, cause, name)
	}
	checked := make(chan error, 1)
	go func() {
		if opts.reachCopyDir != nil {
			opts.reachCopyDir()
		}
		checked <- func() error {
			state, stateErr := os.Stat(s.StateDir)
			copies, copiesErr := os.Stat(s.StateCopyDir)
			if stateErr == nil && copiesErr == nil && os.SameFile(state, copies) {
				return fmt.Errorf("Set %s to another folder than %s. In the same folder, a copy would replace the state in use.", src.name("state_copy_dir"), src.name("state_dir"))
			}
			if !noStore {
				return nil
			}
			entries, err := os.ReadDir(s.StateCopyDir)
			if err != nil {
				return unreadable(pathless(err))
			}
			for _, e := range entries {
				if e.Name() == store.FileName {
					return fmt.Errorf("Stop serve, then copy %s from %s to %s. To start without it, move it out of %s.", store.FileName, s.StateCopyDir, s.StateDir, s.StateCopyDir)
				}
			}
			return nil
		}()
	}()
	bound := time.NewTimer(cmp.Or(opts.copyDirBound, stateCopyDirBound))
	defer bound.Stop()
	select {
	case err := <-checked:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-bound.C:
		if noStore {
			return unreadable(fmt.Errorf("it did not answer within %d seconds", int(stateCopyDirBound.Seconds())))
		}
		return nil
	}
}
