package blockfs

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// File type bits (POSIX values, as used by WinFsp-FUSE).
const (
	ModeTypeMask = 0170000
	ModeDir      = 0040000
	ModeReg      = 0100000
	ModeLink     = 0120000
)

// RootIno is the inode number of the root directory.
const RootIno = 1

// BlockRef points at the stored bytes of one logical block.
type BlockRef struct {
	Obj   uint64   `json:"o"`           // object id; 0 means a hole (all zeros)
	Off   int64    `json:"f,omitempty"` // offset of the block inside the object
	Len   int64    `json:"l,omitempty"` // stored length
	Valid int64    `json:"v,omitempty"` // valid prefix if shorter than Len (after a truncate)
	Hash  []byte   `json:"h,omitempty"` // SHA-256 of the stored bytes
	CRC   []uint32 `json:"c,omitempty"` // CRC-32C of every PieceSize piece
}

// ValidLen is the number of meaningful bytes in the block.
func (r BlockRef) ValidLen() int64 {
	if r.Valid > 0 && r.Valid < r.Len {
		return r.Valid
	}
	return r.Len
}

// IsHole reports whether the block is not stored.
func (r BlockRef) IsHole() bool { return r.Obj == 0 }

// Node is a file, directory or symlink.
type Node struct {
	Ino    uint64     `json:"i"`
	Parent uint64     `json:"p"`
	Name   string     `json:"n"`
	Mode   uint32     `json:"m"`
	Size   int64      `json:"s,omitempty"`
	Atime  int64      `json:"at,omitempty"`
	Mtime  int64      `json:"mt,omitempty"`
	Ctime  int64      `json:"ct,omitempty"`
	Btime  int64      `json:"bt,omitempty"`
	Flags  uint32     `json:"fl,omitempty"`
	Target string     `json:"tg,omitempty"`
	Blocks []BlockRef `json:"b,omitempty"`

	children map[string]uint64 // folded name -> ino (directories only)
	typ      uint32            // file type bits, immutable after creation (read without locks)

	// run time state
	mu      sync.Mutex
	dirty   map[int64]*dirtyBlock
	deleted atomic.Bool
}

// IsDir reports whether n is a directory.
func (n *Node) IsDir() bool { return n.kind() == ModeDir }

func (n *Node) kind() uint32 {
	if n.typ != 0 {
		return n.typ
	}
	return n.Mode & ModeTypeMask
}

// IsLink reports whether n is a symbolic link.
func (n *Node) IsLink() bool { return n.kind() == ModeLink }

// attrCopy returns a copy of the node without data block references.
func (n *Node) attrCopy() *Node {
	return &Node{Ino: n.Ino, Parent: n.Parent, Name: n.Name, Mode: n.Mode, Size: n.Size,
		Atime: n.Atime, Mtime: n.Mtime, Ctime: n.Ctime, Btime: n.Btime, Flags: n.Flags, Target: n.Target}
}

// Object is one object stored in a cloud account.
type Object struct {
	ID    uint64 `json:"id"`
	Key   string `json:"k"`
	Store string `json:"st"`
	Size  int64  `json:"sz"`

	refs      int64
	zeroSince time.Time
	deleting  bool
}

// TraceEntry is one step of a recorded access sequence.
type TraceEntry struct {
	Ino uint64 `json:"i"`
	Off int64  `json:"o"` // piece aligned file offset
}

// op is one metadata journal record.
type op struct {
	T     string       `json:"t"`
	N     *Node        `json:"n,omitempty"`
	Ino   uint64       `json:"ino,omitempty"`
	Idx   int64        `json:"x,omitempty"`
	R     *BlockRef    `json:"r,omitempty"`
	O     *Object      `json:"o,omitempty"`
	ID    uint64       `json:"id,omitempty"`
	Key   string       `json:"k,omitempty"`
	Trace []TraceEntry `json:"tr,omitempty"`
}

// state is the whole metadata of a drive.
type state struct {
	Version int                     `json:"version"`
	Layout  Layout                  `json:"layout"`
	NextIno uint64                  `json:"nextIno"`
	NextObj uint64                  `json:"nextObj"`
	Seq     uint64                  `json:"seq"`
	Nodes   map[uint64]*Node        `json:"nodes"`
	Objects map[uint64]*Object      `json:"objects"`
	Traces  map[string][]TraceEntry `json:"traces,omitempty"`

	hash map[[32]byte]BlockRef
}

func newState(l Layout) *state {
	now := time.Now().UnixNano()
	st := &state{Version: 1, Layout: l, NextIno: RootIno + 1, NextObj: 1,
		Nodes: map[uint64]*Node{}, Objects: map[uint64]*Object{}, Traces: map[string][]TraceEntry{}}
	st.Nodes[RootIno] = &Node{Ino: RootIno, Parent: RootIno, Mode: ModeDir | 0777,
		Atime: now, Mtime: now, Ctime: now, Btime: now, Flags: 0x10}
	st.rebuild()
	return st
}

// fold maps a name to its case-insensitive key (Windows semantics).
func fold(name string) string {
	return strings.Map(unicode.ToUpper, name)
}

// rebuild recomputes the derived indexes after loading.
func (st *state) rebuild() {
	st.hash = map[[32]byte]BlockRef{}
	for _, o := range st.Objects {
		o.refs = 0
	}
	for _, n := range st.Nodes {
		n.typ = n.Mode & ModeTypeMask
		if n.IsDir() {
			n.children = map[string]uint64{}
		}
	}
	for _, n := range st.Nodes {
		if n.Ino != RootIno {
			if p, ok := st.Nodes[n.Parent]; ok && p.IsDir() {
				p.children[fold(n.Name)] = n.Ino
			}
		}
		for _, r := range n.Blocks {
			st.ref(r, +1)
		}
	}
	now := time.Now()
	for _, o := range st.Objects {
		if o.refs == 0 {
			o.zeroSince = now
		}
	}
}

func (st *state) ref(r BlockRef, d int64) {
	if r.IsHole() {
		return
	}
	o, ok := st.Objects[r.Obj]
	if !ok {
		return
	}
	o.refs += d
	if o.refs <= 0 {
		o.refs = 0
		o.zeroSince = time.Now()
	} else {
		o.zeroSince = time.Time{}
	}
	if d > 0 && len(r.Hash) == 32 && r.Valid == 0 {
		var h [32]byte
		copy(h[:], r.Hash)
		st.hash[h] = r
	}
}

// apply executes one journal record against the state.
func (st *state) apply(o *op) error {
	switch o.T {
	case "node":
		n := o.N
		if n == nil {
			return errors.New("node op without node")
		}
		if n.Ino >= st.NextIno {
			st.NextIno = n.Ino + 1
		}
		cur, ok := st.Nodes[n.Ino]
		if !ok {
			cur = &Node{Ino: n.Ino, typ: n.Mode & ModeTypeMask}
			st.Nodes[n.Ino] = cur
			if n.Mode&ModeTypeMask == ModeDir {
				cur.children = map[string]uint64{}
			}
		} else if cur.Ino != RootIno && (cur.Parent != n.Parent || cur.Name != n.Name) {
			if p, ok := st.Nodes[cur.Parent]; ok && p.children != nil {
				if p.children[fold(cur.Name)] == cur.Ino {
					delete(p.children, fold(cur.Name))
				}
			}
		}
		if mode := cur.kind() | n.Mode&^ModeTypeMask; cur.Mode != mode {
			cur.Mode = mode
		}
		cur.Parent, cur.Name, cur.Size = n.Parent, n.Name, n.Size
		cur.Atime, cur.Mtime, cur.Ctime, cur.Btime = n.Atime, n.Mtime, n.Ctime, n.Btime
		cur.Flags, cur.Target = n.Flags, n.Target
		if cur.Ino != RootIno {
			p, ok := st.Nodes[cur.Parent]
			if !ok || !p.IsDir() {
				return fmt.Errorf("node %d: parent %d missing", cur.Ino, cur.Parent)
			}
			p.children[fold(cur.Name)] = cur.Ino
		}
		st.trim(cur)
	case "del":
		n, ok := st.Nodes[o.Ino]
		if !ok {
			return nil
		}
		if p, ok := st.Nodes[n.Parent]; ok && p.children != nil && p.children[fold(n.Name)] == n.Ino {
			delete(p.children, fold(n.Name))
		}
		for _, r := range n.Blocks {
			st.ref(r, -1)
		}
		n.Blocks = nil
		delete(st.Nodes, o.Ino)
	case "blk":
		n, ok := st.Nodes[o.Ino]
		if !ok || o.R == nil {
			return nil
		}
		for int64(len(n.Blocks)) <= o.Idx {
			n.Blocks = append(n.Blocks, BlockRef{})
		}
		st.ref(n.Blocks[o.Idx], -1)
		n.Blocks[o.Idx] = *o.R
		st.ref(*o.R, +1)
		st.trimTail(n)
	case "obj":
		if o.O == nil {
			return errors.New("obj op without object")
		}
		obj := *o.O
		obj.zeroSince = time.Now()
		st.Objects[obj.ID] = &obj
		if obj.ID >= st.NextObj {
			st.NextObj = obj.ID + 1
		}
	case "objdel":
		obj, ok := st.Objects[o.ID]
		if !ok {
			return nil
		}
		for h, r := range st.hash {
			if r.Obj == obj.ID {
				delete(st.hash, h)
			}
		}
		delete(st.Objects, o.ID)
	case "trace":
		if len(o.Trace) == 0 {
			delete(st.Traces, o.Key)
		} else {
			st.Traces[o.Key] = o.Trace
		}
	default:
		return fmt.Errorf("unknown journal op %q", o.T)
	}
	return nil
}

// trim drops block references past the end of the file and marks a partial
// last block as only partially valid.
func (st *state) trim(n *Node) {
	if n.IsDir() || n.IsLink() {
		return
	}
	bs := st.Layout.BlockSize
	nb := (n.Size + bs - 1) / bs
	if int64(len(n.Blocks)) > nb {
		for _, r := range n.Blocks[nb:] {
			st.ref(r, -1)
		}
		n.Blocks = n.Blocks[:nb:nb]
	}
	if nb > 0 && int64(len(n.Blocks)) == nb {
		last := &n.Blocks[nb-1]
		if !last.IsHole() {
			valid := n.Size - (nb-1)*bs
			if valid < last.ValidLen() {
				last.Valid = valid
			}
		}
	}
	st.trimTail(n)
}

// trimTail removes trailing holes from the block list.
func (st *state) trimTail(n *Node) {
	i := len(n.Blocks)
	for i > 0 && n.Blocks[i-1].IsHole() {
		i--
	}
	n.Blocks = n.Blocks[:i]
}

// ---------------------------------------------------------------------------
// Journal: snapshot + write-ahead log in a local directory.

const (
	snapName = "snapshot.json.gz"
	walName  = "journal.wal"
)

type journal struct {
	dir      string
	mu       sync.Mutex
	f        *os.File
	w        *bufio.Writer
	size     int64
	dirty    bool
	lastSync time.Time
}

func openJournal(dir string) (*journal, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &journal{dir: dir}, nil
}

// load reads the snapshot and replays the WAL. It returns nil, nil if the
// directory holds no metadata.
func (j *journal) load() (*state, error) {
	st, err := readSnapshotFile(filepath.Join(j.dir, snapName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, name := range []string{walName + ".old", walName} {
		if err := replayWAL(st, filepath.Join(j.dir, name)); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func readSnapshotFile(path string) (*state, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeSnapshot(b)
}

func decodeSnapshot(b []byte) (*state, error) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("metadata snapshot: %w", err)
	}
	defer zr.Close()
	st := &state{}
	if err := json.NewDecoder(zr).Decode(st); err != nil {
		return nil, fmt.Errorf("metadata snapshot: %w", err)
	}
	if st.Nodes == nil || st.Nodes[RootIno] == nil {
		return nil, errors.New("metadata snapshot: no root directory")
	}
	if st.Objects == nil {
		st.Objects = map[uint64]*Object{}
	}
	if st.Traces == nil {
		st.Traces = map[string][]TraceEntry{}
	}
	st.rebuild()
	return st, nil
}

// replayWAL applies all complete records. A torn final record (crash while
// writing) is ignored: that is the transaction recovery rule.
func replayWAL(st *state, path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return nil // partial line without newline: torn write, ignore
		}
		if err != nil {
			return err
		}
		var o op
		if jerr := json.Unmarshal(line, &o); jerr != nil {
			return nil // corrupt tail: stop replay here
		}
		if aerr := st.apply(&o); aerr != nil {
			return fmt.Errorf("journal replay: %w", aerr)
		}
		if st.Seq < ^uint64(0) {
			st.Seq++
		}
	}
}

func encodeSnapshot(st *state) ([]byte, error) {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err := json.NewEncoder(zw).Encode(st); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeSnapshot atomically replaces the snapshot and removes the rotated WAL
// (journal.wal.old) whose records the snapshot contains. Records appended
// after the rotation stay in journal.wal.
func (j *journal) writeSnapshot(data []byte) error {
	tmp := filepath.Join(j.dir, snapName+".tmp")
	if err := writeFileSync(tmp, data); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(j.dir, snapName)); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(j.dir, walName+".old")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (j *journal) append(o *op) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		f, err := os.OpenFile(filepath.Join(j.dir, walName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		st, _ := f.Stat()
		if st != nil {
			j.size = st.Size()
		}
		j.f, j.w = f, bufio.NewWriterSize(f, 256<<10)
	}
	b = append(b, '\n')
	n, err := j.w.Write(b)
	j.size += int64(n)
	j.dirty = true
	return err
}

// sync flushes buffered records and fsyncs the WAL.
func (j *journal) sync() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil || !j.dirty {
		return nil
	}
	if err := j.w.Flush(); err != nil {
		return err
	}
	j.dirty = false
	j.lastSync = time.Now()
	return j.f.Sync()
}

func (j *journal) walSize() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.size
}

func (j *journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return nil
	}
	err := j.w.Flush()
	if serr := j.f.Sync(); err == nil {
		err = serr
	}
	if cerr := j.f.Close(); err == nil {
		err = cerr
	}
	j.f, j.w = nil, nil
	return err
}
