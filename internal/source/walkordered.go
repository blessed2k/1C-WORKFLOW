package source

import (
	"container/heap"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// walkOrdered calls fn exactly as filepath.WalkDir(root, fn) does: the same
// paths, entries and errors, in the same order, with the same handling of
// SkipDir and SkipAll. Only the directory listings are read differently: up
// to workers goroutines read them ahead of the walk, the ones the walk needs
// soonest first. On Windows the walk of an export with 90 000 directories
// took four and a half seconds, nearly all of it listing directories one
// after another; read ahead by 12 goroutines it took about one second.
func walkOrdered(root string, workers int, fn fs.WalkDirFunc) error {
	info, err := os.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		r := newDirReader(workers)
		defer r.close()
		err = r.walk(root, fs.FileInfoToDirEntry(info), r.listing(root, nil), fn)
	}
	if err == filepath.SkipDir || err == filepath.SkipAll {
		return nil
	}
	return err
}

// readAhead bounds the listings the readers hold read but not yet reached by
// the walk. Without it the readers list the whole export long before a walk
// that waits on module scans gets there: an export of 184 000 entries kept its
// every listing alive, and the process peaked at several times the memory of
// the sequential walk.
const readAhead = 512

// dirListing is the os.ReadDir result of one directory, read by whoever takes
// it first: a reader goroutine ahead of the walk or the walk itself.
type dirListing struct {
	path string
	// key is the position in walk order: the entry indexes from the root.
	key   []int32
	taken atomic.Bool
	done  chan struct{}

	// Set before done is closed.
	entries []fs.DirEntry
	subdirs []*dirListing // per entry; nil unless the entry is a directory
	err     error
}

// dirReader reads directory listings ahead of one walk.
type dirReader struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  listingQueue
	closed bool
	// ahead counts the listings readers took and the walk has not waited for
	// yet; readers stop taking more at readAhead. A subtree the walk skips
	// keeps its count: the readers then slow down, the walk stays the same.
	ahead int
	wg    sync.WaitGroup
}

func newDirReader(workers int) *dirReader {
	r := &dirReader{}
	r.cond = sync.NewCond(&r.mu)
	for range workers {
		r.wg.Add(1)
		go r.work()
	}
	return r
}

// listing returns a listing of path, not yet read.
func (r *dirReader) listing(path string, key []int32) *dirListing {
	return &dirListing{path: path, key: key, done: make(chan struct{})}
}

// walk is filepath.walkDir with the listing of path taken from l.
func (r *dirReader) walk(path string, d fs.DirEntry, l *dirListing, fn fs.WalkDirFunc) error {
	if err := fn(path, d, nil); err != nil || !d.IsDir() {
		if err == filepath.SkipDir && d.IsDir() {
			// Successfully skipped directory.
			err = nil
		}
		return err
	}

	r.wait(l)
	entries, subdirs, err := l.entries, l.subdirs, l.err
	if err != nil {
		// Second call, to report ReadDir error.
		err = fn(path, d, err)
		if err != nil {
			if err == filepath.SkipDir && d.IsDir() {
				err = nil
			}
			return err
		}
	}

	for i, d1 := range entries {
		path1 := filepath.Join(path, d1.Name())
		if err := r.walk(path1, d1, subdirs[i], fn); err != nil {
			if err == filepath.SkipDir {
				break
			}
			return err
		}
		// The subtree is walked: its listings are no longer needed.
		subdirs[i] = nil
	}
	return nil
}

// wait returns once l is read, reading it here if no reader has taken it.
func (r *dirReader) wait(l *dirListing) {
	if l.taken.CompareAndSwap(false, true) {
		r.read(l)
		return
	}
	<-l.done
	r.release()
}

// release frees the read-ahead place of a listing a reader took.
func (r *dirReader) release() {
	r.mu.Lock()
	r.ahead--
	r.mu.Unlock()
	r.cond.Broadcast()
}

// read lists l and queues its subdirectories for the readers.
func (r *dirReader) read(l *dirListing) {
	entries, err := os.ReadDir(l.path)
	subdirs := make([]*dirListing, len(entries))
	var found []*dirListing
	for i, e := range entries {
		if e.IsDir() {
			key := make([]int32, len(l.key)+1)
			copy(key, l.key)
			key[len(l.key)] = int32(i)
			subdirs[i] = r.listing(filepath.Join(l.path, e.Name()), key)
			found = append(found, subdirs[i])
		}
	}
	l.entries, l.subdirs, l.err = entries, subdirs, err
	close(l.done)

	if len(found) == 0 {
		return
	}
	r.mu.Lock()
	if !r.closed {
		for _, s := range found {
			heap.Push(&r.queue, s)
		}
	}
	r.mu.Unlock()
	r.cond.Broadcast()
}

// work reads queued listings, earliest in walk order first, until close.
func (r *dirReader) work() {
	defer r.wg.Done()
	for {
		r.mu.Lock()
		for (len(r.queue) == 0 || r.ahead >= readAhead) && !r.closed {
			r.cond.Wait()
		}
		if r.closed {
			r.mu.Unlock()
			return
		}
		l := heap.Pop(&r.queue).(*dirListing)
		r.ahead++
		r.mu.Unlock()
		if l.taken.CompareAndSwap(false, true) {
			r.read(l)
		} else {
			r.release() // the walk got there first and read it itself
		}
	}
}

// close stops the readers and waits for them; a listing being read is
// finished first.
func (r *dirReader) close() {
	r.mu.Lock()
	r.closed = true
	r.queue = nil
	r.mu.Unlock()
	r.cond.Broadcast()
	r.wg.Wait()
}

// listingQueue orders listings by their position in walk order (a pre-order:
// a directory before its subdirectories, siblings by entry index).
type listingQueue []*dirListing

func (q listingQueue) Len() int { return len(q) }

func (q listingQueue) Less(i, j int) bool {
	a, b := q[i].key, q[j].key
	for k := 0; k < len(a) && k < len(b); k++ {
		if a[k] != b[k] {
			return a[k] < b[k]
		}
	}
	return len(a) < len(b)
}

func (q listingQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }

func (q *listingQueue) Push(x any) { *q = append(*q, x.(*dirListing)) }

func (q *listingQueue) Pop() any {
	old := *q
	n := len(old)
	l := old[n-1]
	old[n-1] = nil
	*q = old[:n-1]
	return l
}
