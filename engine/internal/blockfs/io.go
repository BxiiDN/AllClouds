package blockfs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"time"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var errRetry = errors.New("block must be stored again")

// dirtyBlock is written data that is still only in RAM.
type dirtyBlock struct {
	data     []byte // always BlockSize long
	ver      uint64 // incremented on every modification
	since    time.Time
	inflight bool
}

// ---------------------------------------------------------------------------
// read path

// Read reads from an open file.
func (f *FS) Read(fh uint64, p []byte, off int64) (int, error) {
	h, err := f.handle(fh)
	if err != nil {
		return 0, err
	}
	n := h.node
	if n.IsDir() {
		return 0, ErrIsDir
	}
	f.mu.RLock()
	size := n.Size
	f.mu.RUnlock()
	if off >= size || len(p) == 0 {
		return 0, nil
	}
	if rem := size - off; int64(len(p)) > rem {
		p = p[:rem]
	}
	if err := f.readNode(n, p, off, false, h.traceKey); err != nil {
		return 0, err
	}
	f.stats.BytesRead.Add(int64(len(p)))
	f.readAhead(h, off, int64(len(p)), size)
	return len(p), nil
}

// readNode fills p with file data at off. prefetch reads only warm the cache.
func (f *FS) readNode(n *Node, p []byte, off int64, prefetch bool, traceKey string) error {
	bs := f.layout.BlockSize
	for len(p) > 0 {
		idx := off / bs
		boff := off % bs
		cnt := min(int64(len(p)), bs-boff)
		dst := p[:cnt]
		n.mu.Lock()
		if db, ok := n.dirty[idx]; ok {
			c := 0
			if boff < int64(len(db.data)) {
				c = copy(dst, db.data[boff:min(int64(len(db.data)), boff+cnt)])
			}
			clear(dst[c:])
			n.mu.Unlock()
		} else {
			n.mu.Unlock()
			f.mu.RLock()
			var ref BlockRef
			if idx < int64(len(n.Blocks)) {
				ref = n.Blocks[idx]
			}
			f.mu.RUnlock()
			if err := f.readRef(ref, boff, dst, prefetch, n.Ino, idx*bs, traceKey); err != nil {
				return err
			}
		}
		p = p[cnt:]
		off += cnt
	}
	return nil
}

// readRef copies bytes [boff, boff+len(dst)) of a stored block into dst.
func (f *FS) readRef(ref BlockRef, boff int64, dst []byte, prefetch bool, ino uint64, blockStart int64, traceKey string) error {
	valid := ref.ValidLen()
	if ref.IsHole() || boff >= valid {
		clear(dst)
		return nil
	}
	if end := boff + int64(len(dst)); end > valid {
		clear(dst[valid-boff:])
		dst = dst[:valid-boff]
	}
	f.mu.RLock()
	obj := f.st.Objects[ref.Obj]
	f.mu.RUnlock()
	if obj == nil {
		f.logf("blockfs: block references missing object %d", ref.Obj)
		return ErrIO
	}
	first := boff / PieceSize
	last := (boff + int64(len(dst)) - 1) / PieceSize
	pieces, err := f.getPieces(obj, ref, first, last, prefetch, ino, blockStart, traceKey)
	if err != nil {
		return err
	}
	pos := boff
	out := dst
	for i := first; i <= last; i++ {
		data := pieces[i-first]
		inPiece := pos - i*PieceSize
		c := copy(out, data[inPiece:])
		out = out[c:]
		pos += int64(c)
	}
	if len(out) != 0 {
		return ErrIO
	}
	return nil
}

func pieceLen(ref BlockRef, i int64) int64 {
	return min(PieceSize, ref.Len-i*PieceSize)
}

// getPieces returns pieces first..last of a block, downloading missing ones
// with as few ranged requests as possible.
func (f *FS) getPieces(obj *Object, ref BlockRef, first, last int64, prefetch bool, ino uint64, blockStart int64, traceKey string) ([][]byte, error) {
	out := make([][]byte, last-first+1)
	type wait struct {
		i int64
		c *flightCall
	}
	var waits []wait
	var lead []int64
	var leadCalls []*flightCall
	for i := first; i <= last; i++ {
		k := pieceKey{obj.ID, ref.Off + i*PieceSize}
		if d, ok := f.cache.get(k); ok {
			out[i-first] = d
			continue
		}
		if !prefetch && traceKey != "" {
			f.tr.record(traceKey, ino, blockStart+i*PieceSize)
		}
		c, leader := f.fl.begin(k)
		if leader {
			lead = append(lead, i)
			leadCalls = append(leadCalls, c)
		} else {
			waits = append(waits, wait{i, c})
		}
	}
	// download contiguous runs we lead
	var firstErr error
	for s := 0; s < len(lead); {
		e := s
		for e+1 < len(lead) && lead[e+1] == lead[e]+1 {
			e++
		}
		err := f.downloadRun(obj, ref, lead[s], lead[e], leadCalls[s:e+1], prefetch)
		for k := s; k <= e; k++ {
			c := leadCalls[k]
			if err == nil {
				out[lead[k]-first] = c.data
			} else {
				c.err = err
			}
			f.fl.end(pieceKey{obj.ID, ref.Off + lead[k]*PieceSize}, c)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		s = e + 1
	}
	for _, w := range waits {
		w.c.wg.Wait()
		if w.c.err != nil {
			if firstErr == nil {
				firstErr = w.c.err
			}
			continue
		}
		out[w.i-first] = w.c.data
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// downloadRun fetches pieces a..b of a block in one ranged request and
// verifies every piece checksum.
func (f *FS) downloadRun(obj *Object, ref BlockRef, a, b int64, calls []*flightCall, prefetch bool) error {
	store, ok := f.pool.Get(obj.Store)
	if !ok {
		f.logf("blockfs: object %s is on account %s which is not attached", obj.Key, obj.Store)
		return ErrIO
	}
	sem := f.dlSem
	if prefetch {
		sem = f.pfSem
	}
	if err := sem.acquire(f.ctx); err != nil {
		return ErrClosed
	}
	defer sem.release()
	off := ref.Off + a*PieceSize
	length := (b-a)*PieceSize + pieceLen(ref, b)
	// Network and provider errors are retried without limit (the read
	// simply waits until the connection is back); only missing objects and
	// repeated checksum mismatches, which retrying cannot fix, end the read.
	var lastErr error
	corrupt := 0
	for attempt := 0; corrupt < 6; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(backoff(attempt)):
			case <-f.ctx.Done():
				return ErrClosed
			}
		}
		if attempt > 0 && attempt%10 == 0 {
			f.logf("blockfs: still waiting for %s (attempt %d): %v", obj.Store, attempt, lastErr)
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(f.ctx, 2*time.Minute)
		data, err := store.GetRange(ctx, obj.Key, off, length)
		cancel()
		f.stats.recordLatency(obj.Store, time.Since(start))
		if err != nil {
			f.stats.Errors.Add(1)
			lastErr = err
			if errors.Is(err, ErrNotFound) {
				break
			}
			continue
		}
		f.stats.BytesDownloaded.Add(int64(len(data)))
		f.stats.Requests.Add(1)
		if int64(len(data)) != length {
			lastErr = fmt.Errorf("short read %d of %d", len(data), length)
			corrupt++
			continue
		}
		okAll := true
		pos := int64(0)
		for i := a; i <= b; i++ {
			pl := pieceLen(ref, i)
			piece := data[pos : pos+pl : pos+pl]
			if int(i) < len(ref.CRC) && crc32.Checksum(piece, castagnoli) != ref.CRC[i] {
				okAll = false
				break
			}
			calls[i-a].data = piece
			pos += pl
		}
		if !okAll {
			f.stats.ChecksumErrors.Add(1)
			lastErr = errors.New("checksum mismatch")
			corrupt++
			continue
		}
		for i := a; i <= b; i++ {
			f.cache.put(pieceKey{obj.ID, ref.Off + i*PieceSize}, calls[i-a].data)
		}
		return nil
	}
	f.logf("blockfs: download %s [%d+%d] failed: %v", obj.Key, off, length, lastErr)
	return ErrIO
}

// backoffBase is the first retry delay (a variable so tests can shorten it).
var backoffBase = 250 * time.Millisecond

func backoff(attempt int) time.Duration {
	d := backoffBase << min(attempt, 7)
	return min(d, 30*time.Second)
}

// readAhead grows the window on sequential access and prefetches ahead.
func (f *FS) readAhead(h *Handle, off, n, size int64) {
	t := f.Tuning()
	h.mu.Lock()
	end := off + n
	seq := off == h.nextOff || (off == 0 && h.nextOff < 0)
	if seq {
		h.window = min(h.window*2, t.ReadAheadMax)
	} else {
		h.window = t.ReadAheadMin
		h.prefTo = 0
	}
	h.nextOff = end
	from := max(end, h.prefTo)
	to := min(end+h.window, size)
	if !seq || from >= to {
		h.mu.Unlock()
		return
	}
	h.prefTo = to
	h.mu.Unlock()
	f.prefetchRange(h.node, from, to)
}

// prefetchRange warms the cache asynchronously, one block at a time.
func (f *FS) prefetchRange(n *Node, from, to int64) {
	bs := f.layout.BlockSize
	for off := from; off < to; {
		blockEnd := (off/bs + 1) * bs
		e := min(blockEnd, to)
		if !f.pfTasks.tryAcquire() {
			return
		}
		f.wg.Add(1)
		go func(off, e int64) {
			defer f.wg.Done()
			defer f.pfTasks.release()
			buf := make([]byte, e-off)
			_ = f.readNode(n, buf, off, true, "")
			f.stats.BytesPrefetched.Add(e - off)
		}(off, e)
		off = e
	}
}

// ---------------------------------------------------------------------------
// write path

// Write writes to an open file. Data stays in a RAM buffer until uploaded.
func (f *FS) Write(fh uint64, p []byte, off int64) (int, error) {
	h, err := f.handle(fh)
	if err != nil {
		return 0, err
	}
	n := h.node
	if n.IsDir() {
		return 0, ErrIsDir
	}
	if off < 0 {
		return 0, ErrInval
	}
	if f.closed.Load() {
		return 0, ErrClosed
	}
	bs := f.layout.BlockSize
	written := 0
	for len(p) > 0 {
		idx := off / bs
		boff := off % bs
		cnt := min(int64(len(p)), bs-boff)
		if err := f.writeBlock(n, idx, boff, p[:cnt]); err != nil {
			return written, err
		}
		p = p[cnt:]
		off += cnt
		written += int(cnt)
	}
	f.stats.BytesWritten.Add(int64(written))
	return written, nil
}

// growStep is the granularity in which a dirty block buffer grows, so small
// files only occupy (and count against the RAM limit with) what they use.
const growStep = 64 << 10

func extentFor(need, bs int64) int64 {
	e := (need + growStep - 1) / growStep * growStep
	return min(e, bs)
}

func (f *FS) writeBlock(n *Node, idx, boff int64, data []byte) error {
	bs := f.layout.BlockSize
	need := boff + int64(len(data))
	for {
		n.mu.Lock()
		db := n.dirty[idx]
		cur := int64(-1)
		if db != nil {
			cur = int64(len(db.data))
		}
		n.mu.Unlock()

		switch {
		case db != nil && need <= cur:
			n.mu.Lock()
			if n.dirty[idx] != db || int64(len(db.data)) < need {
				n.mu.Unlock()
				continue
			}
			f.applyWrite(n, db, idx, boff, data)
			return nil

		case db != nil: // grow the buffer; reserve RAM without holding n.mu
			ext := extentFor(need, bs)
			delta := ext - cur
			if err := f.reserveDirty(delta); err != nil {
				return err
			}
			n.mu.Lock()
			if n.dirty[idx] != db || int64(len(db.data)) != cur {
				n.mu.Unlock()
				f.releaseDirty(delta)
				continue
			}
			nb := make([]byte, ext)
			copy(nb, db.data)
			db.data = nb
			f.applyWrite(n, db, idx, boff, data)
			return nil

		default: // new dirty block
			f.mu.RLock()
			var ref BlockRef
			if idx < int64(len(n.Blocks)) {
				ref = n.Blocks[idx]
			}
			f.mu.RUnlock()
			needBase := !ref.IsHole() && !(boff == 0 && need >= ref.ValidLen())
			ext := need
			if needBase {
				ext = max(ext, ref.ValidLen())
			}
			ext = extentFor(ext, bs)
			if err := f.reserveDirty(ext); err != nil {
				return err
			}
			buf := make([]byte, ext)
			if needBase {
				if err := f.readRef(ref, 0, buf[:ref.ValidLen()], false, 0, 0, ""); err != nil {
					f.releaseDirty(ext)
					return err
				}
			}
			n.mu.Lock()
			if n.dirty == nil {
				n.dirty = map[int64]*dirtyBlock{}
			}
			if n.dirty[idx] != nil {
				n.mu.Unlock()
				f.releaseDirty(ext)
				continue
			}
			f.mu.RLock()
			var curRef BlockRef
			if idx < int64(len(n.Blocks)) {
				curRef = n.Blocks[idx]
			}
			f.mu.RUnlock()
			if !sameRef(curRef, ref) { // committed meanwhile: our base is stale
				n.mu.Unlock()
				f.releaseDirty(ext)
				continue
			}
			db = &dirtyBlock{data: buf, since: time.Now()}
			n.dirty[idx] = db
			f.dmu.Lock()
			f.dirtyNodes[n] = struct{}{}
			f.dmu.Unlock()
			f.applyWrite(n, db, idx, boff, data)
			return nil
		}
	}
}

// applyWrite copies data into a dirty buffer and updates the file size.
// Caller holds n.mu; it is released here.
func (f *FS) applyWrite(n *Node, db *dirtyBlock, idx, boff int64, data []byte) {
	copy(db.data[boff:], data)
	db.ver++
	if db.since.IsZero() {
		db.since = time.Now()
	}
	end := idx*f.layout.BlockSize + boff + int64(len(data))
	f.mu.Lock()
	if end > n.Size {
		n.Size = end
	}
	n.Mtime = time.Now().UnixNano()
	f.mu.Unlock()
	n.mu.Unlock()
}

// rejectGrace is how long uploads must keep being refused before writers
// that wait for RAM get an error instead of waiting (a variable for tests).
var rejectGrace = 60 * time.Second

// isRejection reports whether an upload error means the provider refuses the
// upload (as opposed to a network outage, which is waited out).
func isRejection(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, k := range []string{"http 401", "http 403", "unauthorized", "invalid_grant", "couldn't fetch token", "forbidden", "insufficient permission", ": errno "} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

func (f *FS) noteUploadError(err error) {
	if !isRejection(err) {
		return
	}
	f.rejectSince.CompareAndSwap(0, time.Now().UnixNano())
	f.rejectMsg.Store(err.Error())
	f.dcond.Broadcast() // let waiting writers re-check
}

func (f *FS) noteUploadOK() {
	if f.rejectSince.Swap(0) != 0 {
		f.dcond.Broadcast()
	}
}

// uploadsRejected reports whether uploads have been refused for longer than
// rejectGrace without any success in between.
func (f *FS) uploadsRejected() bool {
	since := f.rejectSince.Load()
	return since != 0 && time.Since(time.Unix(0, since)) >= rejectGrace
}

// UploadProblem describes why uploads are refused ("" when they work).
func (f *FS) UploadProblem() string {
	if f.rejectSince.Load() == 0 {
		return ""
	}
	s, _ := f.rejectMsg.Load().(string)
	return s
}

// reserveDirty blocks the writer while too much unsent data is in RAM.
func (f *FS) reserveDirty(n int64) error {
	f.dmu.Lock()
	defer f.dmu.Unlock()
	waited := false
	for f.dirtyBytes+n > f.Tuning().DirtyBytes && f.dirtyBytes > 0 {
		if f.closed.Load() {
			return ErrClosed
		}
		if f.uploadsRejected() {
			return ErrUploadsRejected
		}
		if !waited {
			f.stats.WriteStalls.Add(1)
			waited = true
		}
		f.dcond.Wait()
	}
	f.dirtyBytes += n
	return nil
}

func (f *FS) releaseDirty(n int64) {
	if n == 0 {
		return
	}
	f.dmu.Lock()
	f.dirtyBytes -= n
	f.dmu.Unlock()
	f.dcond.Broadcast()
}

// Flush starts uploading a file's dirty blocks (called on close).
func (f *FS) Flush(fh uint64) error {
	h, err := f.handle(fh)
	if err != nil {
		return err
	}
	f.kick(h.node)
	return nil
}

func (f *FS) kick(n *Node) {
	n.mu.Lock()
	idxs := make([]int64, 0, len(n.dirty))
	for idx, db := range n.dirty {
		if !db.inflight {
			idxs = append(idxs, idx)
		}
	}
	n.mu.Unlock()
	for _, idx := range idxs {
		f.wg.Add(1)
		go func(idx int64) {
			defer f.wg.Done()
			_ = f.flushBlock(n, idx)
		}(idx)
	}
}

// Fsync waits until all data of the file is stored in the cloud.
func (f *FS) Fsync(fh uint64) error {
	h, err := f.handle(fh)
	if err != nil {
		return err
	}
	// The flush keeps running in the background; the caller gets an error
	// instead of waiting forever when the account refuses uploads.
	done := make(chan error, 1)
	go func() { done <- f.flushNode(f.ctx, h.node) }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for waiting := true; waiting; {
		select {
		case err := <-done:
			if err != nil {
				return err
			}
			waiting = false
		case <-tick.C:
			if f.uploadsRejected() {
				return ErrUploadsRejected
			}
		}
	}
	f.persistAttrIfClean(h.node)
	return f.j.sync()
}

func (f *FS) flushNode(ctx context.Context, n *Node) error {
	for round := 0; ; round++ {
		n.mu.Lock()
		idxs := make([]int64, 0, len(n.dirty))
		for idx := range n.dirty {
			idxs = append(idxs, idx)
		}
		n.mu.Unlock()
		if len(idxs) == 0 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var wg sync.WaitGroup
		errs := make([]error, len(idxs))
		for i, idx := range idxs {
			wg.Add(1)
			go func(i int, idx int64) {
				defer wg.Done()
				errs[i] = f.flushBlock(n, idx)
			}(i, idx)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil && !errors.Is(e, errRetry) {
				return e
			}
		}
		if round > 1000 {
			return ErrIO
		}
	}
}

// flushBlock uploads one dirty block and commits its new reference.
func (f *FS) flushBlock(n *Node, idx int64) error {
	bs := f.layout.BlockSize
	n.mu.Lock()
	db, ok := n.dirty[idx]
	if !ok {
		n.mu.Unlock()
		return nil
	}
	if db.inflight {
		n.mu.Unlock()
		// another goroutine uploads it; wait a little and let the caller loop
		time.Sleep(20 * time.Millisecond)
		return nil
	}
	if n.deleted.Load() {
		delete(n.dirty, idx)
		n.mu.Unlock()
		f.releaseDirty(int64(len(db.data)))
		return nil
	}
	db.inflight = true
	ver := db.ver
	f.mu.RLock()
	size := n.Size
	f.mu.RUnlock()
	l := min(bs, size-idx*bs)
	if l < 0 {
		l = 0
	}
	buf := make([]byte, l)
	copy(buf, db.data)
	n.mu.Unlock()

	ref, err := f.storeBlock(buf)

	n.mu.Lock()
	db.inflight = false
	if err != nil {
		n.mu.Unlock()
		return err
	}
	f.mu.Lock()
	if !ref.IsHole() {
		if o := f.st.Objects[ref.Obj]; o == nil || o.deleting {
			// deduplicated against an object that is being garbage collected
			f.mu.Unlock()
			n.mu.Unlock()
			return errRetry
		}
	}
	current := n.dirty[idx] == db // false if a truncate dropped the block meanwhile
	if current && !n.deleted.Load() && f.st.Nodes[n.Ino] == n && idx*bs < n.Size {
		if v := n.Size - idx*bs; !ref.IsHole() && v < ref.Len {
			ref.Valid = v // file shrank during the upload
		}
		err = f.applyLog(&op{T: "blk", Ino: n.Ino, Idx: idx, R: &ref})
	}
	f.mu.Unlock()
	released := false
	if err == nil && current && db.ver == ver {
		delete(n.dirty, idx)
		released = true
	} else if err == nil && current {
		db.since = time.Now() // rewritten during upload: wait again before re-uploading
	}
	clean := len(n.dirty) == 0
	n.mu.Unlock()
	if released {
		f.releaseDirty(int64(len(db.data)))
	}
	if clean {
		f.dmu.Lock()
		delete(f.dirtyNodes, n)
		f.dmu.Unlock()
		f.persistAttrIfClean(n)
	}
	return err
}

func sameRef(a, b BlockRef) bool {
	return a.Obj == b.Obj && a.Off == b.Off && a.Len == b.Len && a.Valid == b.Valid
}

func allZero(b []byte) bool {
	for len(b) >= 8 {
		if b[0]|b[1]|b[2]|b[3]|b[4]|b[5]|b[6]|b[7] != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func pieceCRCs(b []byte) []uint32 {
	out := make([]uint32, 0, (len(b)+PieceSize-1)/PieceSize)
	for len(b) > 0 {
		n := min(len(b), PieceSize)
		out = append(out, crc32.Checksum(b[:n], castagnoli))
		b = b[n:]
	}
	return out
}

// storeBlock makes block content durable in the cloud and returns its
// reference: zero blocks become holes, known content is deduplicated, small
// blocks are packed and large blocks become their own object.
func (f *FS) storeBlock(buf []byte) (BlockRef, error) {
	if len(buf) == 0 || allZero(buf) {
		f.stats.ZeroBlocks.Add(1)
		return BlockRef{}, nil
	}
	sum := sha256.Sum256(buf)
	f.mu.RLock()
	if r, ok := f.st.hash[sum]; ok {
		if o := f.st.Objects[r.Obj]; o != nil && !o.deleting && r.Len == int64(len(buf)) {
			f.mu.RUnlock()
			f.stats.DedupBlocks.Add(1)
			f.stats.DedupBytes.Add(int64(len(buf)))
			r.Valid = 0
			return r, nil
		}
	}
	f.mu.RUnlock()
	// another flush may be uploading identical content right now
	f.ufMu.Lock()
	// re-check: an identical upload may have finished since the first lookup
	f.mu.RLock()
	if r, ok := f.st.hash[sum]; ok {
		if o := f.st.Objects[r.Obj]; o != nil && !o.deleting && r.Len == int64(len(buf)) {
			f.mu.RUnlock()
			f.ufMu.Unlock()
			f.stats.DedupBlocks.Add(1)
			f.stats.DedupBytes.Add(int64(len(buf)))
			r.Valid = 0
			return r, nil
		}
	}
	f.mu.RUnlock()
	if call, ok := f.uploading[sum]; ok {
		f.ufMu.Unlock()
		<-call.done
		if call.err == nil {
			f.stats.DedupBlocks.Add(1)
			f.stats.DedupBytes.Add(int64(len(buf)))
			return call.ref, nil
		}
		return BlockRef{}, call.err
	}
	call := &uploadCall{done: make(chan struct{})}
	f.uploading[sum] = call
	f.ufMu.Unlock()
	call.ref, call.err = f.storeNew(buf, sum)
	if call.err == nil {
		// publish the location now so identical blocks flushed before this
		// one is committed are deduplicated too (validated again at commit)
		f.mu.Lock()
		f.st.hash[sum] = call.ref
		f.mu.Unlock()
	}
	f.ufMu.Lock()
	delete(f.uploading, sum)
	f.ufMu.Unlock()
	close(call.done)
	return call.ref, call.err
}

type uploadCall struct {
	done chan struct{}
	ref  BlockRef
	err  error
}

func (f *FS) storeNew(buf []byte, sum [32]byte) (BlockRef, error) {
	crcs := pieceCRCs(buf)
	if int64(len(buf)) < f.Tuning().PackThreshold {
		obj, off, err := f.pk.add(buf)
		if err != nil {
			return BlockRef{}, err
		}
		return BlockRef{Obj: obj, Off: off, Len: int64(len(buf)), Hash: sum[:], CRC: crcs}, nil
	}
	obj, err := f.uploadObject(buf)
	if err != nil {
		return BlockRef{}, err
	}
	return BlockRef{Obj: obj, Off: 0, Len: int64(len(buf)), Hash: sum[:], CRC: crcs}, nil
}

func (f *FS) newObjectKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("allcloud/%s/o/%s/%s", f.layout.DriveID, h[:2], h)
}

// uploadObject uploads data as a new object and registers it. It retries on
// other accounts when one fails.
func (f *FS) uploadObject(data []byte) (uint64, error) {
	if err := f.upSem.acquire(f.ctx); err != nil {
		return 0, ErrClosed
	}
	defer f.upSem.release()
	f.stats.PendingUploads.Add(1)
	defer f.stats.PendingUploads.Add(-1)
	key := f.newObjectKey()
	// Upload errors are retried without limit (on other accounts too) until
	// the connection is back; only "all accounts are full" ends the upload.
	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(backoff(attempt)):
			case <-f.ctx.Done():
				return 0, ErrClosed
			}
		}
		if attempt > 0 && attempt%10 == 0 {
			f.logf("blockfs: upload still waiting (attempt %d): %v", attempt, lastErr)
		}
		store, err := f.pool.Pick(int64(len(data)))
		if err != nil {
			f.pool.RefreshUsage(f.ctx, true)
			lastErr = err
			if attempt >= 2 {
				return 0, ErrNoSpace
			}
			continue
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(f.ctx, 10*time.Minute)
		err = store.Put(ctx, key, data)
		cancel()
		f.stats.recordLatency(store.ID(), time.Since(start))
		if err != nil {
			f.stats.Errors.Add(1)
			f.pool.MarkFailed(store.ID())
			lastErr = err
			f.logf("blockfs: upload to %s failed (attempt %d): %v", store.ID(), attempt+1, err)
			f.noteUploadError(err)
			continue
		}
		f.noteUploadOK()
		f.pool.MarkOK(store.ID())
		f.stats.BytesUploaded.Add(int64(len(data)))
		f.stats.Requests.Add(1)
		f.mu.Lock()
		id := f.st.NextObj
		err = f.applyLog(&op{T: "obj", O: &Object{ID: id, Key: key, Store: store.ID(), Size: int64(len(data))}})
		f.mu.Unlock()
		if err != nil {
			return 0, err
		}
		return id, nil
	}
}

// ---------------------------------------------------------------------------
// packer: groups small blocks into larger objects to save API requests

type packItem struct {
	data []byte
	done chan packResult
}

type packResult struct {
	obj uint64
	off int64
	err error
}

type packer struct {
	f     *FS
	in    chan packItem
	quit  chan struct{}
	once  sync.Once
	ended chan struct{}
}

func newPacker(f *FS) *packer {
	return &packer{f: f, in: make(chan packItem, 256), quit: make(chan struct{}), ended: make(chan struct{})}
}

func (p *packer) add(data []byte) (uint64, int64, error) {
	it := packItem{data: data, done: make(chan packResult, 1)}
	select {
	case p.in <- it:
	case <-p.ended:
		return 0, 0, ErrClosed
	}
	r := <-it.done
	return r.obj, r.off, r.err
}

func (p *packer) stop() { p.once.Do(func() { close(p.quit) }) }

func (p *packer) run() {
	defer p.f.wg.Done()
	defer close(p.ended)
	var batch []packItem
	var size int64
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	flush := func() {
		if len(batch) == 0 {
			return
		}
		items := batch
		batch, size = nil, 0
		buf := make([]byte, 0, func() int {
			t := 0
			for _, it := range items {
				t += len(it.data)
			}
			return t
		}())
		offs := make([]int64, len(items))
		for i, it := range items {
			offs[i] = int64(len(buf))
			buf = append(buf, it.data...)
		}
		p.f.wg.Add(1)
		go func() {
			defer p.f.wg.Done()
			id, err := p.f.uploadObject(buf)
			if err == nil {
				p.f.stats.PackedBlocks.Add(int64(len(items)))
			}
			for i, it := range items {
				it.done <- packResult{obj: id, off: offs[i], err: err}
			}
		}()
	}
	for {
		select {
		case it := <-p.in:
			if len(batch) == 0 {
				timer.Reset(300 * time.Millisecond)
			}
			batch = append(batch, it)
			size += int64(len(it.data))
			if size >= p.f.Tuning().PackTarget {
				timer.Stop()
				flush()
			}
		case <-timer.C:
			flush()
		case <-p.quit:
			flush()
			// fail anything that arrives after shutdown
			for {
				select {
				case it := <-p.in:
					it.done <- packResult{err: ErrClosed}
				default:
					return
				}
			}
		}
	}
}
