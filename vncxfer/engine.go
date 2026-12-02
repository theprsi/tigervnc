package main

// Transfer engine, used by the agent (viewer side) and the CLI. All network
// connections go from here to the helper: downloads GET chunks, uploads PUT
// them. Each job runs `streams` connections in parallel; a failed stream
// puts its chunk back and reconnects with backoff, so a dropped link
// resumes where it stopped. Progress survives restarts: downloads keep a
// local journal of finished chunks, uploads ask the helper ("have").

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	dirDown = "down" // remote -> local
	dirUp   = "up"   // local -> remote
)

type Job struct {
	ID      string    `json:"id"`
	Dir     string    `json:"dir"`
	Name    string    `json:"name"`
	Host    string    `json:"host"`
	Files   []FileEnt `json:"files"`
	Chunk   int64     `json:"chunk"`
	State   string    `json:"state"` // queued running paused verifying done failed cancelled
	Err     string    `json:"err,omitempty"`
	Dest    string    `json:"dest,omitempty"` // final folder (local or remote path)
	Created time.Time `json:"created"`
	Ended   time.Time `json:"ended,omitempty"`
	Total   int64     `json:"total"`
	SetClip bool      `json:"setclip,omitempty"` // put result on the local clipboard when done
	ClipSeq int64     `json:"clipseq,omitempty"` // local clipboard seq when the job started

	done     atomic.Int64
	fileDone []atomic.Int64
	paused   atomic.Bool
	reconn   atomic.Int32 // streams currently reconnecting
	rate     rateMeter
	cancel   context.CancelFunc
	mu       sync.Mutex
	pauseCh  chan struct{}
	startedA time.Time
	doneAt   int64 // bytes already done when this run started
}

type chunkRef struct {
	file int
	off  int64
	n    int64
}

func (j *Job) key(c chunkRef) string {
	return j.Files[c.file].Rel + "\t" + strconv.FormatInt(c.off, 10)
}

func (j *Job) chunks() []chunkRef {
	var out []chunkRef
	for i, f := range j.Files {
		if f.Dir || f.Size == 0 {
			continue
		}
		for off := int64(0); off < f.Size; off += j.Chunk {
			n := j.Chunk
			if off+n > f.Size {
				n = f.Size - off
			}
			out = append(out, chunkRef{i, off, n})
		}
	}
	return out
}

func (j *Job) stagingDir() string { return filepath.Join(transfersDir(), ".incoming", j.ID) }

// --- rate meter: bytes/s over the last ~5 s ---

type rateMeter struct {
	mu      sync.Mutex
	samples [10]struct {
		t time.Time
		b int64
	}
	i int
}

func (r *rateMeter) add(total int64) {
	r.mu.Lock()
	r.samples[r.i%len(r.samples)] = struct {
		t time.Time
		b int64
	}{time.Now(), total}
	r.i++
	r.mu.Unlock()
}

func (r *rateMeter) rate() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.i < 2 {
		return 0
	}
	n := len(r.samples)
	if r.i < n {
		n = r.i
	}
	newest := r.samples[(r.i-1)%len(r.samples)]
	oldest := r.samples[(r.i-n)%len(r.samples)]
	dt := newest.t.Sub(oldest.t).Seconds()
	if dt <= 0 {
		return 0
	}
	return float64(newest.b-oldest.b) / dt
}

// --- engine ---

type engine struct {
	cl      *client
	streams int
	stateD  string
	mu      sync.Mutex
	jobs    []*Job
	onEvent func(j *Job) // called on state changes (from any goroutine)
}

func newEngine(cl *client, host string) *engine {
	d := filepath.Join(stateDir(), "jobs", strings.NewReplacer(":", "_", "/", "_", "\\", "_").Replace(host))
	os.MkdirAll(d, 0o700)
	e := &engine{cl: cl, streams: 8, stateD: d, onEvent: func(*Job) {}}
	e.load()
	return e
}

func (e *engine) load() {
	ents, _ := os.ReadDir(e.stateD)
	for _, de := range ents {
		if !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(e.stateD, de.Name()))
		if err != nil {
			continue
		}
		j := &Job{}
		if json.Unmarshal(b, j) != nil {
			continue
		}
		j.fileDone = make([]atomic.Int64, len(j.Files))
		if j.State == "running" || j.State == "verifying" || j.State == "queued" {
			j.State = "interrupted"
		}
		if j.State == "done" {
			j.done.Store(j.Total)
		}
		e.jobs = append(e.jobs, j)
	}
	// oldest first
	for i := 1; i < len(e.jobs); i++ {
		for k := i; k > 0 && e.jobs[k].Created.Before(e.jobs[k-1].Created); k-- {
			e.jobs[k], e.jobs[k-1] = e.jobs[k-1], e.jobs[k]
		}
	}
}

func (e *engine) save(j *Job) {
	j.mu.Lock()
	b, _ := json.Marshal(j)
	j.mu.Unlock()
	p := filepath.Join(e.stateD, j.ID+".json")
	os.WriteFile(p+".tmp", b, 0o600)
	os.Rename(p+".tmp", p)
}

func (e *engine) setState(j *Job, st, msg string) {
	j.mu.Lock()
	j.State, j.Err = st, msg
	if st == "done" || st == "failed" || st == "cancelled" {
		j.Ended = time.Now()
	}
	j.mu.Unlock()
	e.save(j)
	e.onEvent(j)
}

func (e *engine) find(id string) *Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func (e *engine) list() []*Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*Job(nil), e.jobs...)
}

func newJob(dir, host string, files []FileEnt) *Job {
	j := &Job{ID: jobName(), Dir: dir, Host: host, Files: files, Chunk: defaultChunk, State: "queued", Created: time.Now()}
	for _, f := range files {
		j.Total += f.Size
	}
	j.Name = summarize(files)
	j.fileDone = make([]atomic.Int64, len(files))
	return j
}

func summarize(files []FileEnt) string {
	var tops []string
	n := 0
	for _, f := range files {
		if !strings.Contains(f.Rel, "/") {
			tops = append(tops, f.Rel)
		}
		if !f.Dir {
			n++
		}
	}
	s := strings.Join(tops, ", ")
	if len(tops) > 2 {
		s = tops[0] + fmt.Sprintf(" +%d more", len(tops)-1)
	}
	return s
}

// start queues and runs a job in the background.
func (e *engine) start(j *Job) {
	e.mu.Lock()
	// ID clash (two jobs in one second): bump
	for _, o := range e.jobs {
		if o.ID == j.ID && o != j {
			j.ID += "x"
		}
	}
	if e.find0(j) == nil {
		e.jobs = append(e.jobs, j)
	}
	e.mu.Unlock()
	go e.run(j)
}

func (e *engine) find0(j *Job) *Job {
	for _, o := range e.jobs {
		if o == j {
			return o
		}
	}
	return nil
}

func (e *engine) pause(j *Job, on bool) {
	j.mu.Lock()
	if on && !j.paused.Load() {
		j.paused.Store(true)
		j.pauseCh = make(chan struct{})
		if j.State == "running" {
			j.State = "paused"
		}
	} else if !on && j.paused.Load() {
		j.paused.Store(false)
		close(j.pauseCh)
		if j.State == "paused" {
			j.State = "running"
		}
	}
	j.mu.Unlock()
	e.save(j)
	e.onEvent(j)
}

func (e *engine) cancelJob(j *Job) {
	j.mu.Lock()
	c := j.cancel
	j.mu.Unlock()
	if c != nil {
		c()
	} else if j.State != "done" {
		e.setState(j, "cancelled", "")
		e.cleanup(j)
	}
}

func (e *engine) cleanup(j *Job) {
	if j.Dir == dirDown {
		os.RemoveAll(j.stagingDir())
		os.Remove(j.stagingDir() + ".journal")
	}
	// remote staging of a cancelled upload is left; the helper's next
	// transfer to the same id never happens, and the folder is hidden.
}

func (e *engine) remove(j *Job) {
	e.mu.Lock()
	for i, o := range e.jobs {
		if o == j {
			e.jobs = append(e.jobs[:i], e.jobs[i+1:]...)
			break
		}
	}
	e.mu.Unlock()
	os.Remove(filepath.Join(e.stateD, j.ID+".json"))
}

func (e *engine) run(j *Job) {
	ctx, cancel := context.WithCancel(context.Background())
	j.mu.Lock()
	j.cancel = cancel
	j.startedA = time.Now()
	j.mu.Unlock()
	defer func() {
		cancel()
		j.mu.Lock()
		j.cancel = nil
		j.mu.Unlock()
	}()
	if j.paused.Load() {
		j.State = "paused"
	} else {
		e.setState(j, "running", "")
	}
	err := e.transfer(ctx, j)
	if ctx.Err() != nil {
		e.setState(j, "cancelled", "")
		e.cleanup(j)
		return
	}
	if err != nil {
		e.setState(j, "failed", err.Error())
		return
	}
	e.setState(j, "done", "")
}

func (e *engine) transfer(ctx context.Context, j *Job) error {
	have := map[string]bool{}
	if j.Dir == dirDown {
		if err := os.MkdirAll(j.stagingDir(), 0o755); err != nil {
			return err
		}
		have = readJournal(j.stagingDir() + ".journal")
	} else {
		c, err := e.dialRetry(ctx, j)
		if err != nil {
			return err
		}
		r, _, err := c.call(&Msg{Op: "have", ID: j.ID}, nil, 0)
		c.Close()
		if err != nil {
			return err
		}
		for _, k := range r.Keys {
			have[k] = true
		}
	}
	var todo []chunkRef
	j.done.Store(0)
	for i := range j.fileDone {
		j.fileDone[i].Store(0)
	}
	for _, c := range j.chunks() {
		if have[j.key(c)] {
			j.done.Add(c.n)
			j.fileDone[c.file].Add(c.n)
		} else {
			todo = append(todo, c)
		}
	}
	j.doneAt = j.done.Load()
	if err := e.runChunks(ctx, j, todo); err != nil {
		return err
	}
	e.setState(j, "verifying", "")
	return e.finishRetry(ctx, j)
}

// errPermanent marks verify failures that reconnecting cannot fix.
var errPermanent = errors.New("permanent")

func (e *engine) finishRetry(ctx context.Context, j *Job) error {
	delay := time.Second
	for tries := 0; ; tries++ {
		err := e.finish(ctx, j, 0)
		var re *remoteErr
		if err == nil || errors.As(err, &re) || errors.Is(err, errPermanent) || ctx.Err() != nil || tries >= 60 {
			return err
		}
		j.reconn.Add(1)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		j.reconn.Add(-1)
		if delay < 15*time.Second {
			delay *= 2
		}
	}
}

func readJournal(p string) map[string]bool {
	have := map[string]bool{}
	f, err := os.Open(p)
	if err != nil {
		return have
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		have[sc.Text()] = true
	}
	return have
}

func (e *engine) dialRetry(ctx context.Context, j *Job) (*conn, error) {
	delay := time.Second
	for tries := 0; ; tries++ {
		c, err := e.cl.dial(10 * time.Second)
		if err == nil {
			return c, nil
		}
		var re *remoteErr
		if errors.As(err, &re) || tries >= 120 { // auth errors don't heal by retrying
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if delay < 15*time.Second {
			delay *= 2
		}
	}
}

func (e *engine) runChunks(ctx context.Context, j *Job, todo []chunkRef) error {
	if len(todo) == 0 {
		return nil
	}
	parent := ctx
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	queue := make(chan chunkRef, len(todo))
	for _, c := range todo {
		queue <- c
	}
	var remaining atomic.Int64
	remaining.Store(int64(len(todo)))
	var jmu sync.Mutex
	var journal *os.File
	if j.Dir == dirDown {
		var err error
		journal, err = os.OpenFile(j.stagingDir()+".journal", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer journal.Close()
	}
	files := newFileCache()
	defer files.closeAll()

	n := e.streams
	if len(todo) < n {
		n = len(todo)
	}
	errc := make(chan error, n)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				j.rate.add(j.done.Load())
				e.onEvent(j)
			}
		}
	}()
	allDone := make(chan struct{})
	for w := 0; w < n; w++ {
		go func() {
			var c *conn
			lost := false
			defer func() {
				if c != nil {
					c.Close()
				}
			}()
			for {
				if remaining.Load() == 0 {
					errc <- nil
					return
				}
				var ch chunkRef
				select {
				case <-ctx.Done():
					errc <- ctx.Err()
					return
				case ch = <-queue:
				case <-allDone:
					errc <- nil
					return
				}
				for j.paused.Load() {
					j.mu.Lock()
					pc := j.pauseCh
					j.mu.Unlock()
					if pc == nil {
						break
					}
					select {
					case <-pc:
					case <-ctx.Done():
					}
					if ctx.Err() != nil {
						break
					}
				}
				if c == nil {
					// only a stream that lost its connection counts as reconnecting
					if lost {
						j.reconn.Add(1)
					}
					var err error
					c, err = e.dialRetry(ctx, j)
					if lost {
						j.reconn.Add(-1)
					}
					if err != nil {
						queue <- ch
						errc <- err
						return
					}
				}
				err := e.moveChunk(c, j, ch, files)
				if err != nil {
					queue <- ch
					var re *remoteErr
					if errors.As(err, &re) && strings.HasPrefix(re.msg, "changed") {
						errc <- fmt.Errorf("%s: %s", j.Files[ch.file].Rel, re.msg)
						return
					}
					if ctx.Err() != nil {
						errc <- ctx.Err()
						return
					}
					debugf("stream error on %s@%d: %v", j.Files[ch.file].Rel, ch.off, err)
					c.Close() // network error: reconnect and carry on
					c = nil
					lost = true
					continue
				}
				lost = false
				if journal != nil {
					jmu.Lock()
					fmt.Fprintln(journal, j.key(ch))
					jmu.Unlock()
				}
				j.done.Add(ch.n)
				j.fileDone[ch.file].Add(ch.n)
				if remaining.Add(-1) == 0 {
					close(allDone)
				}
			}
		}()
	}
	var first error
	for w := 0; w < n; w++ {
		if err := <-errc; err != nil && first == nil {
			first = err
			stop() // a fatal error stops the other streams
		}
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	if first == nil && remaining.Load() != 0 {
		return errors.New("transfer incomplete")
	}
	return first
}

// moveChunk transfers one chunk over c.
func (e *engine) moveChunk(c *conn, j *Job, ch chunkRef, files *fileCache) error {
	f := j.Files[ch.file]
	c.c.SetDeadline(time.Now().Add(2 * time.Minute))
	defer c.c.SetDeadline(time.Time{})
	if j.Dir == dirDown {
		r, body, err := c.call(&Msg{Op: "get", Path: f.Abs, Off: ch.off, Len: ch.n, Size: f.Size, Mtime: f.Mtime}, nil, 2*defaultChunk+(1<<20))
		if err != nil {
			return err
		}
		data := body
		if r.Z {
			if data, err = decompressChunk(body, ch.n); err != nil {
				return err
			}
		}
		if int64(len(data)) != ch.n {
			return errors.New("short chunk")
		}
		if h := sha256.Sum256(data); subtle.ConstantTimeCompare(h[:], r.Hash) != 1 {
			return errors.New("chunk hash mismatch")
		}
		rel, err := safeRel(f.Rel)
		if err != nil {
			return &remoteErr{"changed: " + err.Error(), nil}
		}
		fh, err := files.get(filepath.Join(j.stagingDir(), rel))
		if err != nil {
			return &remoteErr{"changed: " + err.Error(), nil}
		}
		_, err = fh.WriteAt(data, ch.off)
		return err
	}
	// upload
	fh, err := files.getRead(f.Abs)
	if err != nil {
		return &remoteErr{"changed: " + err.Error(), nil}
	}
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := (*bp)[:ch.n]
	if _, err := fh.ReadAt(buf, ch.off); err != nil {
		return &remoteErr{"changed: " + err.Error(), nil}
	}
	h := sha256.Sum256(buf)
	body, z := compressChunk(buf)
	_, _, err = c.call(&Msg{Op: "put", ID: j.ID, Path: f.Rel, Off: ch.off, Len: ch.n, Hash: h[:], Z: z}, body, 0)
	return err
}

type fileCache struct {
	mu sync.Mutex
	m  map[string]*os.File
}

func newFileCache() *fileCache { return &fileCache{m: map[string]*os.File{}} }

func (fc *fileCache) get(p string) (*os.File, error) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if f := fc.m[p]; f != nil {
		return f, nil
	}
	os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	fc.m[p] = f
	return f, nil
}

func (fc *fileCache) getRead(p string) (*os.File, error) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if f := fc.m[p]; f != nil {
		return f, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	fc.m[p] = f
	return f, nil
}

func (fc *fileCache) closeAll() {
	fc.mu.Lock()
	for _, f := range fc.m {
		f.Close()
	}
	fc.mu.Unlock()
}

// finish verifies whole-file checksums. On a mismatch it compares per-chunk
// hashes, re-sends only the chunks that differ, and verifies again (once).
func (e *engine) finish(ctx context.Context, j *Job, attempt int) error {
	c, err := e.dialRetry(ctx, j)
	if err != nil {
		return err
	}
	defer c.Close()
	type res struct {
		i      int
		chunks []byte
		whole  []byte
		err    error
	}
	// sender-side hashes for every file; the receiver checks against them
	var idx []int
	for i, f := range j.Files {
		if !f.Dir && f.Size > 0 {
			idx = append(idx, i)
		}
	}
	local := make([]res, len(j.Files))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, i := range idx {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p := j.Files[i].Abs
			if j.Dir == dirDown {
				rel, _ := safeRel(j.Files[i].Rel)
				p = filepath.Join(j.stagingDir(), rel)
			}
			ch, wh, err := fileHashes(p, j.Chunk)
			local[i] = res{i, ch, wh, err}
		}(i)
	}
	wg.Wait()
	var bad []int
	if j.Dir == dirUp {
		for _, i := range idx {
			if local[i].err != nil {
				return fmt.Errorf("%s: %v: %w", j.Files[i].Rel, local[i].err, errPermanent)
			}
			j.Files[i].Hash = local[i].whole
		}
		var files []FileEnt
		for _, f := range j.Files {
			files = append(files, FileEnt{Rel: f.Rel, Size: f.Size, Mtime: f.Mtime, Dir: f.Dir, Hash: f.Hash})
		}
		r, _, err := c.call(&Msg{Op: "finish", ID: j.ID, Path: j.ID, Files: files, Chunk: j.Chunk}, nil, 0)
		if err == nil {
			j.mu.Lock()
			j.Dest = r.Path
			j.mu.Unlock()
			return nil
		}
		if r == nil || len(r.Bad) == 0 {
			return err
		}
		for _, rel := range r.Bad {
			for _, i := range idx {
				if j.Files[i].Rel == rel {
					bad = append(bad, i)
				}
			}
		}
	} else {
		for _, i := range idx {
			f := j.Files[i]
			r, _, err := c.call(&Msg{Op: "hash", Path: f.Abs, Chunk: j.Chunk}, nil, 1<<20)
			if err != nil {
				return fmt.Errorf("%s: %w", f.Rel, err)
			}
			j.Files[i].Hash = r.Hash
			if local[i].err != nil || subtle.ConstantTimeCompare(local[i].whole, r.Hash) != 1 {
				bad = append(bad, i)
			}
		}
		if len(bad) == 0 {
			return e.publishDown(j)
		}
	}
	if attempt > 0 {
		return fmt.Errorf("checksum mismatch after repair: %s: %w", j.Files[bad[0]].Rel, errPermanent)
	}
	// repair: re-send chunks whose hashes differ
	var todo []chunkRef
	for _, i := range bad {
		f := j.Files[i]
		m := &Msg{Op: "hash", Path: f.Abs, Chunk: j.Chunk}
		if j.Dir == dirUp {
			m = &Msg{Op: "hash", ID: j.ID, Path: f.Rel, Chunk: j.Chunk}
		}
		_, theirs, err := c.call(m, nil, 1<<20)
		mine := local[i].chunks
		for k, off := 0, int64(0); off < f.Size; k, off = k+1, off+j.Chunk {
			n := j.Chunk
			if off+n > f.Size {
				n = f.Size - off
			}
			if err != nil || (k+1)*32 > len(theirs) || (k+1)*32 > len(mine) ||
				subtle.ConstantTimeCompare(theirs[k*32:(k+1)*32], mine[k*32:(k+1)*32]) != 1 {
				todo = append(todo, chunkRef{i, off, n})
				j.done.Add(-n)
				j.fileDone[i].Add(-n)
			}
		}
	}
	e.setState(j, "running", "repairing "+strconv.Itoa(len(todo))+" chunks")
	if err := e.runChunks(ctx, j, todo); err != nil {
		return err
	}
	e.setState(j, "verifying", "")
	if err := e.finish(ctx, j, attempt+1); err != nil {
		return fmt.Errorf("%v: %w", err, errPermanent)
	}
	return nil
}

// publishDown moves a verified download from staging into the transfers
// folder.
func (e *engine) publishDown(j *Job) error {
	for _, f := range j.Files {
		rel, err := safeRel(f.Rel)
		if err != nil {
			return err
		}
		p := filepath.Join(j.stagingDir(), rel)
		if f.Dir {
			os.MkdirAll(p, 0o755)
		} else if f.Size == 0 {
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, nil, 0o644)
		}
		if f.Mtime != 0 && !f.Dir {
			t := time.Unix(0, f.Mtime)
			os.Chtimes(p, t, t)
		}
	}
	final := uniqueDir(filepath.Join(transfersDir(), j.ID))
	if err := os.Rename(j.stagingDir(), final); err != nil {
		return err
	}
	os.Remove(j.stagingDir() + ".journal")
	j.mu.Lock()
	j.Dest = final
	j.mu.Unlock()
	return nil
}

func (j *Job) topPaths() []string {
	var out []string
	for _, f := range j.Files {
		if !strings.Contains(f.Rel, "/") {
			rel, _ := safeRel(f.Rel)
			out = append(out, filepath.Join(j.Dest, rel))
		}
	}
	return out
}

var debug = os.Getenv("VNCXFER_DEBUG") != ""

func debugf(f string, a ...any) {
	if debug {
		fmt.Fprintf(os.Stderr, "vncxfer: "+f+"\n", a...)
	}
}
