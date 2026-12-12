// Package blockfs implements the AllCloud "Cloud SSD": a POSIX-style file
// system whose file data lives exclusively in cloud object stores.
//
// Files are split into fixed-size logical blocks. Each committed block is
// stored inside a cloud object (either alone, or packed together with other
// small blocks), addressed by object key + offset, and described by a SHA-256
// content hash (deduplication) plus a CRC-32C per 256 KiB piece (integrity
// verification of ranged reads).
//
// No file data is ever written to a local disk. The only local state is the
// metadata journal (names, sizes, block references) which is small, and which
// is additionally replicated to the cloud so it can be recovered.
package blockfs

import (
	"fmt"
	"time"
)

// PieceSize is the granularity of ranged reads, read cache entries and CRC
// checksums. A block is always a multiple of PieceSize.
const PieceSize = 256 << 10

// Mode is a performance profile.
type Mode string

const (
	ModeGaming    Mode = "gaming"
	ModeBalanced  Mode = "balanced"
	ModeLowMemory Mode = "lowmemory"
)

// Tuning holds the run-time adjustable parameters. Everything here can be
// changed while a drive is mounted.
type Tuning struct {
	Mode            Mode          `json:"mode"`
	ReadCacheBytes  int64         `json:"readCacheBytes"`  // RAM used for downloaded pieces
	DirtyBytes      int64         `json:"dirtyBytes"`      // RAM allowed for not-yet-uploaded writes
	ReadAheadMin    int64         `json:"readAheadMin"`    // first read-ahead window
	ReadAheadMax    int64         `json:"readAheadMax"`    // largest read-ahead window
	Downloaders     int           `json:"downloaders"`     // parallel ranged GETs
	Uploaders       int           `json:"uploaders"`       // parallel object uploads
	WriteBackDelay  time.Duration `json:"writeBackDelay"`  // how long a dirty block may sit before upload
	PackThreshold   int64         `json:"packThreshold"`   // blocks smaller than this are packed together
	PackTarget      int64         `json:"packTarget"`      // pack objects are uploaded when they reach this size
	PredictiveTrace bool          `json:"predictiveTrace"` // record and replay per-folder access traces
}

// PresetTuning returns the tuning for a mode. The numbers are chosen for a
// machine with 8 GB of RAM (the project's reference laptop) and scale down
// for the low memory profile.
func PresetTuning(m Mode) Tuning {
	switch m {
	case ModeGaming:
		return Tuning{Mode: m, ReadCacheBytes: 768 << 20, DirtyBytes: 256 << 20,
			ReadAheadMin: 1 << 20, ReadAheadMax: 64 << 20, Downloaders: 16, Uploaders: 6,
			WriteBackDelay: 2 * time.Second, PackThreshold: 1 << 20, PackTarget: 8 << 20, PredictiveTrace: true}
	case ModeLowMemory:
		return Tuning{Mode: m, ReadCacheBytes: 96 << 20, DirtyBytes: 48 << 20,
			ReadAheadMin: 256 << 10, ReadAheadMax: 4 << 20, Downloaders: 4, Uploaders: 2,
			WriteBackDelay: 1 * time.Second, PackThreshold: 512 << 10, PackTarget: 4 << 20, PredictiveTrace: false}
	default:
		return Tuning{Mode: ModeBalanced, ReadCacheBytes: 320 << 20, DirtyBytes: 128 << 20,
			ReadAheadMin: 512 << 10, ReadAheadMax: 16 << 20, Downloaders: 8, Uploaders: 4,
			WriteBackDelay: 2 * time.Second, PackThreshold: 1 << 20, PackTarget: 8 << 20, PredictiveTrace: true}
	}
}

// Validate fixes up out-of-range values.
func (t *Tuning) Validate() {
	def := PresetTuning(t.Mode)
	if t.ReadCacheBytes < 16<<20 {
		t.ReadCacheBytes = def.ReadCacheBytes
	}
	if t.DirtyBytes < 16<<20 {
		t.DirtyBytes = def.DirtyBytes
	}
	if t.ReadAheadMin < PieceSize {
		t.ReadAheadMin = PieceSize
	}
	if t.ReadAheadMax < t.ReadAheadMin {
		t.ReadAheadMax = t.ReadAheadMin
	}
	if t.Downloaders < 1 {
		t.Downloaders = def.Downloaders
	}
	if t.Uploaders < 1 {
		t.Uploaders = def.Uploaders
	}
	if t.WriteBackDelay <= 0 {
		t.WriteBackDelay = def.WriteBackDelay
	}
	if t.PackThreshold <= 0 {
		t.PackThreshold = def.PackThreshold
	}
	if t.PackTarget < t.PackThreshold {
		t.PackTarget = def.PackTarget
	}
}

// Layout is fixed when a drive is created; it cannot change afterwards
// because existing block references depend on it.
type Layout struct {
	DriveID   string `json:"driveId"`
	BlockSize int64  `json:"blockSize"`
}

// Validate checks a layout.
func (l Layout) Validate() error {
	if l.DriveID == "" {
		return fmt.Errorf("blockfs: empty drive id")
	}
	if l.BlockSize < PieceSize || l.BlockSize > 64<<20 || l.BlockSize%PieceSize != 0 {
		return fmt.Errorf("blockfs: block size %d must be a multiple of %d between 256 KiB and 64 MiB", l.BlockSize, PieceSize)
	}
	return nil
}
