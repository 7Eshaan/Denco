package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ErrExists is returned by Open when target files already exist and the
// caller didn't allow reusing them.
var ErrExists = errors.New("storage: files already exist")

// ErrReadOnly is returned by WriteAt on read-only storage.
var ErrReadOnly = errors.New("storage: read-only")

// ErrClosed is returned after Close.
var ErrClosed = errors.New("storage: closed")

// Options controls Open.
type Options struct {
	// AllowExisting permits files that already exist on disk. Set it when
	// resuming our own download, or when the user explicitly asks to reuse
	// existing data (it will be hash-checked, and bad pieces overwritten).
	AllowExisting bool
	// MaxOpenFiles caps cached file handles (default 32). Torrents can have
	// thousands of files; OS handle limits are much lower.
	MaxOpenFiles int
	// ReadOnly opens files read-only, creates nothing, and makes WriteAt
	// fail. Used to verify existing data without touching it.
	ReadOnly bool
	// Skipped marks files the user doesn't want (by index). Open doesn't
	// create them when empty; other files are only ever created by writes,
	// and pieces of skipped files aren't downloaded (except where a piece
	// also covers a wanted file, D44).
	Skipped []bool
}

type fileHandle struct {
	f       *os.File
	refs    int  // active ReadAt / WriteAt / Sync operations
	dirty   bool // written since last Sync
	evicted bool // removed from handles map; close once refs == 0
}

// Storage reads and writes torrent byte ranges across the layout's files.
//
// It is safe for concurrent use. ReadAt, WriteAt and Sync execute their OS
// I/O concurrently under ioMu.RLock without holding the handle-table mutex
// (mu); Close and DeleteFiles acquire ioMu.Lock so every handle is idle
// before closing or removing files. Lock order is always ioMu -> mu.
type Storage struct {
	layout   *Layout
	maxOpen  int
	readOnly bool

	ioMu sync.RWMutex // RLock for ReadAt/WriteAt/Sync; Lock for Close/DeleteFiles

	mu      sync.Mutex
	handles map[int]*fileHandle   // file index -> open handle
	opening map[int]chan struct{} // file indexes currently being opened
	dirs    map[string]bool       // parent directories already created
	lru     []int                 // file indexes, least recently used first
	closed  bool
}

// Open prepares storage for layout. Files and directories are created
// lazily on first write, except zero-length files, which are created now
// (no piece ever writes to them).
func Open(layout *Layout, opts Options) (*Storage, error) {
	if !opts.AllowExisting && !opts.ReadOnly {
		if ex := layout.Existing(); len(ex) > 0 {
			return nil, fmt.Errorf("%w: %s", ErrExists, summarize(ex))
		}
	}
	maxOpen := opts.MaxOpenFiles
	if maxOpen <= 0 {
		maxOpen = 32
	}
	s := &Storage{
		layout:   layout,
		maxOpen:  maxOpen,
		readOnly: opts.ReadOnly,
		handles:  make(map[int]*fileHandle, min(maxOpen, len(layout.Files))),
		opening:  make(map[int]chan struct{}),
		dirs:     make(map[string]bool),
		lru:      make([]int, 0, maxOpen),
	}
	for i, f := range layout.Files {
		if f.Length == 0 && !opts.ReadOnly && !(i < len(opts.Skipped) && opts.Skipped[i]) {
			if err := createEmpty(f.Path); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

// Layout returns the layout this storage was opened with.
func (s *Storage) Layout() *Layout { return s.layout }

// ReadAt reads len(p) bytes at torrent offset off. Reading a region whose
// file doesn't exist yet returns an error wrapping os.ErrNotExist.
func (s *Storage) ReadAt(p []byte, off int64) (int, error) {
	return s.span(p, off, false)
}

// WriteAt writes p at torrent offset off, creating files as needed.
func (s *Storage) WriteAt(p []byte, off int64) (int, error) {
	if s.readOnly {
		return 0, ErrReadOnly
	}
	return s.span(p, off, true)
}

// span splits [off, off+len(p)) across files and performs the I/O.
func (s *Storage) span(p []byte, off int64, write bool) (int, error) {
	if off < 0 || off+int64(len(p)) > s.layout.TotalLength() {
		return 0, fmt.Errorf("storage: range [%d,+%d) outside torrent (%d bytes)", off, len(p), s.layout.TotalLength())
	}
	s.ioMu.RLock()
	defer s.ioMu.RUnlock()

	files := s.layout.Files
	i := 0
	if len(files) > 1 {
		// First file whose end is past off.
		i = sort.Search(len(files), func(i int) bool { return files[i].Offset+files[i].Length > off })
	}
	done := 0
	for done < len(p) && i < len(files) {
		f := files[i]
		if f.Length == 0 {
			i++
			continue
		}
		inFile := off + int64(done) - f.Offset
		n := min(int64(len(p)-done), f.Length-inFile)
		fh, err := s.acquireHandle(i, write)
		if err != nil {
			return done, err
		}
		chunk := p[done : done+int(n)]
		if write {
			_, err = fh.f.WriteAt(chunk, inFile)
		} else {
			_, err = fh.f.ReadAt(chunk, inFile)
			if errors.Is(err, io.EOF) {
				// File shorter than expected (never fully written / truncated).
				err = fmt.Errorf("storage: %s is shorter than expected: %w", f.Rel, io.ErrUnexpectedEOF)
			}
		}
		s.releaseHandle(fh)
		if err != nil {
			return done, err
		}
		done += int(n)
		i++
	}
	return done, nil
}

// acquireHandle returns a refcounted open handle for file i, opening (and for
// writes, creating) it if needed. Caller holds s.ioMu.RLock.
func (s *Storage) acquireHandle(i int, create bool) (*fileHandle, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, ErrClosed
		}
		if fh, ok := s.handles[i]; ok {
			s.touch(i)
			fh.refs++
			if create {
				fh.dirty = true
			}
			s.mu.Unlock()
			return fh, nil
		}
		if wait, ok := s.opening[i]; ok {
			s.mu.Unlock()
			<-wait
			continue
		}
		wait := make(chan struct{})
		s.opening[i] = wait
		f := s.layout.Files[i]
		dir := filepath.Dir(f.Path)
		dirDone := s.dirs[dir]
		s.mu.Unlock()

		flags := os.O_RDWR
		if s.readOnly {
			flags = os.O_RDONLY
		}
		var err error
		if create {
			if !dirDone {
				err = os.MkdirAll(dir, 0o755)
			}
			flags |= os.O_CREATE
		}
		var h *os.File
		if err == nil {
			h, err = os.OpenFile(f.Path, flags, 0o644)
		}

		s.mu.Lock()
		delete(s.opening, i)
		close(wait)
		if err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("storage: %w", err)
		}
		if create {
			s.dirs[dir] = true
		}
		var toClose *os.File
		if len(s.handles) >= s.maxOpen {
			toClose = s.evictOldest()
		}
		fh := &fileHandle{f: h, refs: 1, dirty: create}
		s.handles[i] = fh
		s.lru = append(s.lru, i)
		s.mu.Unlock()

		if toClose != nil {
			toClose.Close()
		}
		return fh, nil
	}
}

func (s *Storage) releaseHandle(fh *fileHandle) {
	s.mu.Lock()
	fh.refs--
	var toClose *os.File
	if fh.evicted && fh.refs == 0 {
		toClose = fh.f
		fh.f = nil
	}
	s.mu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

func (s *Storage) touch(i int) {
	n := len(s.lru)
	if n > 0 && s.lru[n-1] == i {
		return // already most-recently used (common single-file fast path)
	}
	for k, v := range s.lru {
		if v == i {
			copy(s.lru[k:], s.lru[k+1:])
			s.lru[n-1] = i
			return
		}
	}
}

// evictOldest removes the least-recently-used handle from the cache and
// returns its *os.File if it has no in-flight operations and can be closed
// immediately. Caller holds s.mu.
func (s *Storage) evictOldest() *os.File {
	oldIdx := s.lru[0]
	copy(s.lru, s.lru[1:])
	s.lru = s.lru[:len(s.lru)-1]
	fh := s.handles[oldIdx]
	delete(s.handles, oldIdx)
	fh.evicted = true
	if fh.refs == 0 {
		f := fh.f
		fh.f = nil
		return f
	}
	return nil
}

// Sync flushes all open files that were written since the last Sync (called
// before saving resume data, so the "have" bitfield never claims pieces that
// only exist in OS buffers).
func (s *Storage) Sync() error {
	s.ioMu.RLock()
	defer s.ioMu.RUnlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	var dirty []*fileHandle
	for _, fh := range s.handles {
		if fh.dirty {
			fh.dirty = false
			fh.refs++
			dirty = append(dirty, fh)
		}
	}
	s.mu.Unlock()

	var errs []error
	for _, fh := range dirty {
		err := fh.f.Sync()
		if err != nil {
			errs = append(errs, err)
			s.mu.Lock()
			fh.dirty = true // retry on the next Sync
			s.mu.Unlock()
		}
		s.releaseHandle(fh)
	}
	return errors.Join(errs...)
}

// Close closes all handles. Further I/O returns ErrClosed.
func (s *Storage) Close() error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.closeHandles()
}

func (s *Storage) closeHandles() error {
	var errs []error
	for i, fh := range s.handles {
		if fh.f != nil {
			if err := fh.f.Close(); err != nil {
				errs = append(errs, err)
			}
			fh.f = nil
		}
		delete(s.handles, i)
	}
	s.lru = nil
	return errors.Join(errs...)
}

// DeleteFiles removes the torrent's files and then any directories that
// became empty, up to (not including) the download root. It never removes
// a directory that still contains anything — e.g. a user's own files —
// and never touches files outside the layout. Missing files are ignored.
func (s *Storage) DeleteFiles() error {
	if s.readOnly {
		return ErrReadOnly
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	s.closeHandles() // Windows can't delete open files
	s.closed = true
	s.mu.Unlock()

	var errs []error
	dirs := map[string]bool{}
	for _, f := range s.layout.Files {
		if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		for d := filepath.Dir(f.Path); d != s.layout.Root && within(s.layout.Root, d); d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	// Deepest first, so children go before parents.
	ordered := make([]string, 0, len(dirs))
	for d := range dirs {
		ordered = append(ordered, d)
	}
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, d := range ordered {
		os.Remove(d) // fails harmlessly if not empty or missing
	}
	return errors.Join(errs...)
}

func createEmpty(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	return f.Close()
}

// summarize lists up to 3 paths for an error message.
func summarize(paths []string) string {
	if len(paths) <= 3 {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:3], ", "), len(paths)-3)
}
