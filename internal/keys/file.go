package keys

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/log/v2"
	"github.com/fsnotify/fsnotify"
	"github.com/indrora/superfund/internal/fsutil"
)

// File is the keyfile on disk plus the last set of keys successfully parsed
// from it. Reads (Set) are lock-free; edits (Add, Remove) are serialized and
// rewrite the file atomically, keeping comments, blank lines and order.
type File struct {
	path string
	log  *log.Logger

	cur atomic.Pointer[Set]
	mu  sync.Mutex // serializes edits and reloads
}

// debounce is how long Watch waits after the last filesystem event before it
// reloads, so an editor's write+rename shows up as a single reload.
const debounce = 250 * time.Millisecond

// OpenFile loads the keyfile at path. A missing file is treated as empty (a
// warning is logged; Add creates it). A file that exists but doesn't parse is
// an error, because starting with the wrong key set is worse than not starting.
func OpenFile(path string, logger *log.Logger) (*File, error) {
	if logger == nil {
		logger = log.Default()
	}
	f := &File{path: path, log: logger}
	f.cur.Store(NewSet(nil))
	if err := f.Reload(); err != nil {
		return nil, err
	}
	return f, nil
}

// Path returns the keyfile path.
func (f *File) Path() string { return f.path }

// Set returns the current key set. It never returns nil.
func (f *File) Set() *Set { return f.cur.Load() }

// Reload re-reads the keyfile. If the file doesn't parse, the previous set is
// kept and the error is returned.
func (f *File) Reload() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reloadLocked()
}

func (f *File) reloadLocked() error {
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		if f.cur.Load().Len() > 0 {
			f.log.Warn("keyfile disappeared; keeping previous keys", "path", f.path)
			return nil
		}
		f.log.Warn("keyfile does not exist; no keys can push yet", "path", f.path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("keyfile %s: %w", f.path, err)
	}
	ks, err := Parse(data)
	if err != nil {
		return fmt.Errorf("keyfile %s: %w", f.path, err)
	}
	set := NewSet(ks)
	old := f.cur.Swap(set)
	if old.Len() != set.Len() {
		f.log.Info("keyfile loaded", "path", f.path, "keys", set.Len())
	}
	return nil
}

// Add appends a key to the keyfile and returns it. The line must be a single
// valid authorized_keys line; options are dropped and the canonical form is
// written.
func (f *File) Add(line string) (Key, error) {
	k, err := ParseLine(line)
	if err != nil {
		return Key{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	err = f.edit(func(data []byte, ks []Key) ([]byte, error) {
		if NewSet(ks).Has(k.Fingerprint) {
			return nil, fmt.Errorf("%w: %s", ErrExists, k.Fingerprint)
		}
		var b bytes.Buffer
		b.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteString(k.AuthorizedLine())
		b.WriteByte('\n')
		return b.Bytes(), nil
	})
	if err != nil {
		return Key{}, err
	}
	return k, nil
}

// Remove deletes every line whose key has fingerprint fp and returns the
// removed keys. Other lines, including comments, are kept byte for byte.
func (f *File) Remove(fp string) ([]Key, error) {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		return nil, fmt.Errorf("%w: empty fingerprint", ErrNotFound)
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	var removed []Key
	err := f.edit(func(data []byte, _ []Key) ([]byte, error) {
		var out bytes.Buffer
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			raw := sc.Text()
			t := strings.TrimSpace(raw)
			if t != "" && !strings.HasPrefix(t, "#") {
				// edit already proved every key line parses.
				if k, err := ParseLine(t); err == nil && k.Fingerprint == fp {
					removed = append(removed, k)
					continue
				}
			}
			out.WriteString(raw)
			out.WriteByte('\n')
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
		if len(removed) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, fp)
		}
		return out.Bytes(), nil
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// editHook, when set by a test, runs in the middle of every edit, between
// reading the keyfile and writing it back.
var editHook func()

// edit rewrites the keyfile with fn's result and reloads it. f.mu must be
// held. fn gets the current contents (nil if the file is missing) and the
// keys in them. A file that doesn't parse isn't edited, since rewriting it
// would either lose the bad line or carry it forward silently; nor is one
// changed by hand while fn ran (fsutil.ErrChanged), so that change isn't
// overwritten.
func (f *File) edit(fn func(data []byte, ks []Key) ([]byte, error)) error {
	err := fsutil.EditFile(f.path, 0o644, func(data []byte) ([]byte, error) {
		ks, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("keyfile %s does not parse, fix it by hand first: %w", f.path, err)
		}
		if editHook != nil {
			editHook()
		}
		return fn(data, ks)
	})
	if err != nil {
		return err
	}
	return f.reloadLocked()
}

// Watch reloads the keyfile whenever it changes on disk, until ctx is done.
// It watches the directory rather than the file, because editors and our own
// atomic writes replace the file by renaming over it.
func (f *File) Watch(ctx context.Context) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	dir := filepath.Dir(f.path)
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return fmt.Errorf("watch %s: %w", dir, err)
	}
	base := filepath.Base(f.path)

	go func() {
		defer w.Close()
		var timer *time.Timer
		fire := make(chan struct{}, 1)
		for {
			select {
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				if filepath.Base(ev.Name) != base {
					continue
				}
				if timer != nil {
					timer.Stop()
				}
				timer = time.AfterFunc(debounce, func() {
					select {
					case fire <- struct{}{}:
					default:
					}
				})
			case <-fire:
				if err := f.Reload(); err != nil {
					f.log.Error("keyfile reload failed; keeping previous keys", "err", err)
				}
			case err, ok := <-w.Errors:
				if !ok {
					return
				}
				f.log.Warn("keyfile watcher error", "err", err)
			}
		}
	}()
	return nil
}
