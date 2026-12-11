package zarrasset

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/pennsieve/timeseries-zarr-go/store"
)

// rootKey is the key of the root metadata of a bundle. A refusal there is a
// real error, since the bundle cannot open without it.
const rootKey = "zarr.json"

// forbiddenAsMissing turns a 403 answer for any object but the root
// zarr.json into store.ErrNotFound.
//
// The reader asks for objects that a bundle may lack: recording.json, and
// shards that hold no data. CloudFront in front of the bucket has no
// ListBucket permission, so it answers 403, not 404, for an absent object.
// Without this wrapper the read would fail with store.ErrForbidden where
// the bundle is merely sparse.
//
// It sits outside the disk cache on purpose. The disk cache records an
// object as missing only when the store below it returns ErrNotFound, and
// it never stores any other error. A 403 can also mean an expired or
// rotated signature, so a "missing" file written to disk would hide a real
// object from every later run. Mapped here, the answer lives only in memory
// for the life of this store: the key goes into a set, so a later read of
// it makes no request, and a new store asks again.
//
// If CloudFront answers 404 for absent objects, delete this type and its
// tests: the HTTP store already maps 404 to store.ErrNotFound, and the disk
// cache then records the absence on disk.
type forbiddenAsMissing struct {
	inner store.Store

	mu      sync.Mutex
	missing map[string]struct{}
}

func newForbiddenAsMissing(inner store.Store) *forbiddenAsMissing {
	return &forbiddenAsMissing{
		inner:   inner,
		missing: map[string]struct{}{},
	}
}

// Get implements store.Store.
func (f *forbiddenAsMissing) Get(ctx context.Context, key string,
) ([]byte, error) {
	if err := f.known(key); err != nil {
		return nil, err
	}
	b, err := f.inner.Get(ctx, key)
	return b, f.convert(key, err)
}

// GetRange implements store.Store.
func (f *forbiddenAsMissing) GetRange(ctx context.Context, key string,
	off, n int64) ([]byte, error) {
	if err := f.known(key); err != nil {
		return nil, err
	}
	b, err := f.inner.GetRange(ctx, key, off, n)
	return b, f.convert(key, err)
}

// GetSuffix implements store.Store.
func (f *forbiddenAsMissing) GetSuffix(ctx context.Context, key string,
	n int64) ([]byte, error) {
	if err := f.known(key); err != nil {
		return nil, err
	}
	b, err := f.inner.GetSuffix(ctx, key, n)
	return b, f.convert(key, err)
}

// known returns ErrNotFound for a key that already answered 403.
func (f *forbiddenAsMissing) known(key string) error {
	if key == rootKey {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.missing[key]; ok {
		return notFound(key)
	}
	return nil
}

// convert maps a 403 on a key other than the root to ErrNotFound and
// remembers the key. Other errors pass through.
func (f *forbiddenAsMissing) convert(key string, err error) error {
	if err == nil || key == rootKey || !errors.Is(err, store.ErrForbidden) {
		return err
	}
	f.mu.Lock()
	f.missing[key] = struct{}{}
	f.mu.Unlock()
	return notFound(key)
}

func notFound(key string) error {
	return fmt.Errorf("%s: forbidden, treated as missing: %w", key,
		store.ErrNotFound)
}
