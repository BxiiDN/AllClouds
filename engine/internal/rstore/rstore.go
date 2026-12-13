// Package rstore adapts an rclone backend (fs.Fs) to the blockfs.Store
// interface. It keeps an in-memory index of object handles ("cloud block
// index") so ranged reads go straight to the provider without a lookup.
package rstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/BxiiDN/AllClouds/engine/internal/blockfs"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/walk"
)

// Store is one cloud account.
type Store struct {
	id string

	fmu sync.RWMutex
	f   fs.Fs

	mu   sync.RWMutex
	objs map[string]fs.Object
}

// New wraps an rclone Fs. The Fs root should be the AllCloud folder of the
// account (e.g. "acct_x:AllCloud").
func New(id string, f fs.Fs) *Store {
	return &Store{id: id, f: f, objs: map[string]fs.Object{}}
}

// ID implements blockfs.Store.
func (s *Store) ID() string { return s.id }

// Fs returns the underlying rclone Fs.
func (s *Store) Fs() fs.Fs {
	s.fmu.RLock()
	defer s.fmu.RUnlock()
	return s.f
}

// SetFs replaces the rclone Fs after a reconnect. Cached object handles
// belong to the old Fs and are dropped.
func (s *Store) SetFs(f fs.Fs) {
	s.fmu.Lock()
	s.f = f
	s.fmu.Unlock()
	s.mu.Lock()
	s.objs = map[string]fs.Object{}
	s.mu.Unlock()
}

// Put implements blockfs.Store.
func (s *Store) Put(ctx context.Context, key string, data []byte) error {
	if err := wait(ctx, &upLimiter, int64(len(data))); err != nil {
		return err
	}
	info := object.NewStaticObjectInfo(key, time.Now(), int64(len(data)), true, nil, s.Fs())
	s.mu.RLock()
	old := s.objs[key]
	s.mu.RUnlock()
	var o fs.Object
	var err error
	if old != nil {
		err = old.Update(ctx, bytes.NewReader(data), info)
		o = old
	} else {
		o, err = s.Fs().Put(ctx, bytes.NewReader(data), info)
	}
	if err != nil {
		return err
	}
	if o.Size() >= 0 && o.Size() != int64(len(data)) {
		return fmt.Errorf("%s: stored size %d, expected %d", key, o.Size(), len(data))
	}
	s.mu.Lock()
	s.objs[key] = o
	s.mu.Unlock()
	return nil
}

func (s *Store) lookup(ctx context.Context, key string) (fs.Object, error) {
	s.mu.RLock()
	o := s.objs[key]
	s.mu.RUnlock()
	if o != nil {
		return o, nil
	}
	o, err := s.Fs().NewObject(ctx, key)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return nil, blockfs.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.objs[key] = o
	s.mu.Unlock()
	return o, nil
}

// GetRange implements blockfs.Store.
func (s *Store) GetRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	o, err := s.lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	if length <= 0 {
		return []byte{}, nil
	}
	if err := wait(ctx, &downLimiter, length); err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx, &fs.RangeOption{Start: off, End: off + length - 1})
	if err != nil {
		if errors.Is(err, fs.ErrorObjectNotFound) {
			s.forget(key)
			return nil, blockfs.ErrNotFound
		}
		return nil, err
	}
	defer rc.Close()
	buf := make([]byte, length)
	n, err := io.ReadFull(rc, buf)
	if err != nil {
		return nil, fmt.Errorf("%s: read %d of %d bytes: %w", key, n, length, err)
	}
	return buf, nil
}

func (s *Store) forget(key string) {
	s.mu.Lock()
	delete(s.objs, key)
	s.mu.Unlock()
}

// Delete implements blockfs.Store.
func (s *Store) Delete(ctx context.Context, key string) error {
	o, err := s.lookup(ctx, key)
	if errors.Is(err, blockfs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	err = o.Remove(ctx)
	if errors.Is(err, fs.ErrorObjectNotFound) {
		err = nil
	}
	if err == nil {
		s.forget(key)
	}
	return err
}

// List implements blockfs.Store. It also refreshes the handle index.
func (s *Store) List(ctx context.Context, prefix string) ([]blockfs.ObjectInfo, error) {
	dir := prefix
	if !strings.HasSuffix(dir, "/") {
		dir = path.Dir(dir)
	}
	dir = strings.TrimSuffix(dir, "/")
	var out []blockfs.ObjectInfo
	found := map[string]fs.Object{}
	err := walk.ListR(ctx, s.Fs(), dir, true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			o, ok := e.(fs.Object)
			if !ok || !strings.HasPrefix(o.Remote(), prefix) {
				continue
			}
			found[o.Remote()] = o
			out = append(out, blockfs.ObjectInfo{Key: o.Remote(), Size: o.Size(), ModTime: o.ModTime(ctx)})
		}
		return nil
	})
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	for k, o := range found {
		s.objs[k] = o
	}
	s.mu.Unlock()
	return out, nil
}

// Usage implements blockfs.Store.
func (s *Store) Usage(ctx context.Context) (blockfs.Usage, error) {
	u := blockfs.Usage{Total: -1, Used: -1, Free: -1}
	about := s.Fs().Features().About
	if about == nil {
		return u, errors.New("provider does not report capacity")
	}
	r, err := about(ctx)
	if err != nil {
		return u, err
	}
	if r.Total != nil {
		u.Total = *r.Total
	}
	if r.Used != nil {
		u.Used = *r.Used
	}
	switch {
	case u.Total > 0 && u.Used >= 0:
		// capacity shown to Windows must match the account page: total - used
		u.Free = max(u.Total-u.Used, 0)
	case r.Free != nil:
		u.Free = *r.Free
	}
	return u, nil
}

// Warm lists the block folder of a drive to fill the handle index, so the
// first reads after mounting do not need a lookup per object.
func (s *Store) Warm(ctx context.Context, driveID string) (int, error) {
	l, err := s.List(ctx, fmt.Sprintf("allcloud/%s/o/", driveID))
	return len(l), err
}

// DriveIDs lists the AllCloud drive folders present in the account.
func (s *Store) DriveIDs(ctx context.Context) ([]string, error) {
	entries, err := s.Fs().List(ctx, "allcloud")
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if d, ok := e.(fs.Directory); ok {
			ids = append(ids, path.Base(d.Remote()))
		}
	}
	return ids, nil
}
