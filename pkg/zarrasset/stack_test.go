package zarrasset

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pennsieve/pennsieve-agent/v2/pkg/zarrasset/zarrassettest"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/viewerassets"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/pennsieve/timeseries-zarr-go/store"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleDir = "../../resources/test/tszarr/sample.zarr"

const (
	testPolicy = "test-policy"
	testSig    = "test-signature"
	testKeyID  = "test-key-pair"
)

// copyBundle copies the sample bundle into a new temp dir and returns it.
func copyBundle(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "bundle.zarr")
	err := filepath.WalkDir(sampleDir, func(p string, d fs.DirEntry,
		err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(sampleDir, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	require.NoError(t, err)
	return dst
}

// seedSigning is the signing that matches what the test server requires.
func seedSigning() *viewerassets.CloudFrontSigning {
	return &viewerassets.CloudFrontSigning{
		Policy:    testPolicy,
		Signature: testSig,
		KeyPairID: testKeyID,
		PolicyInfo: &viewerassets.PolicyInfo{
			ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		},
	}
}

// newServer serves dir and requires the test signing.
func newServer(t *testing.T, dir string) *zarrassettest.Server {
	t.Helper()
	srv := zarrassettest.New(t, dir)
	srv.SetAuth(testPolicy, testSig, testKeyID)
	return srv
}

// stackFor returns a store over srv that is signed with the test signing
// and caches in cacheDir.
func stackFor(srv *zarrassettest.Server, cacheDir string) store.Store {
	s := NewSigner(&fakeGetter{fn: func(int) (
		*viewerassets.GetViewerAssetResponse, error) {
		return nil, errors.New("unexpected renewal")
	}}, "D1", "A1", seedSigning())
	return NewStore(srv.URL, cacheDir, s, nil)
}

// firstContinuous finds the first continuous channel of the sample bundle
// by opening it from disk, and returns its index and the key of its first
// raw chunk.
func firstContinuous(t *testing.T) (int, string) {
	t.Helper()
	b, err := tszarr.Open(context.Background(),
		store.NewFileStore(sampleDir), nil)
	require.NoError(t, err)
	chans := b.Continuous()
	require.NotEmpty(t, chans)
	idx := chans[0].Info().Index
	key := filepath.ToSlash(filepath.Join(strconv.Itoa(idx), "raw", "c", "0"))
	_, err = os.Stat(filepath.Join(sampleDir, filepath.FromSlash(key)))
	require.NoError(t, err, "chunk key %s", key)
	return idx, key
}

// readAll reads every raw sample of a continuous channel.
func readAll(t *testing.T, b *tszarr.Bundle, idx int) []float32 {
	t.Helper()
	ch, ok := b.Channel(idx)
	require.True(t, ok)
	c, ok := ch.(*tszarr.ContinuousChannel)
	require.True(t, ok)
	ctx := context.Background()
	end, err := c.EndUs(ctx)
	require.NoError(t, err)
	var out []float32
	for s, err := range c.Read(ctx, c.OffsetUs, end, nil) {
		require.NoError(t, err)
		out = append(out, s.Values...)
	}
	return out
}

// bits compares float slices exactly, treating NaN as equal to NaN.
func bits(v []float32) []uint32 {
	out := make([]uint32, len(v))
	for i, f := range v {
		out[i] = math.Float32bits(f)
	}
	return out
}

func TestStack_OpenAndReadMatchFileStore(t *testing.T) {
	idx, _ := firstContinuous(t)
	srv := newServer(t, sampleDir)
	ctx := context.Background()

	remote, err := tszarr.Open(ctx, stackFor(srv, t.TempDir()), nil)
	require.NoError(t, err)
	local, err := tszarr.Open(ctx, store.NewFileStore(sampleDir), nil)
	require.NoError(t, err)

	want := readAll(t, local, idx)
	require.NotEmpty(t, want)
	assert.Equal(t, bits(want), bits(readAll(t, remote, idx)))
	assert.Len(t, remote.Channels(), len(local.Channels()))
}

func TestStack_ForbiddenReadsAsMissing(t *testing.T) {
	idx, chunk := firstContinuous(t)
	dir := copyBundle(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "recording.json")))
	require.NoError(t, os.Remove(filepath.Join(dir,
		filepath.FromSlash(chunk))))
	srv := newServer(t, dir)

	b, err := tszarr.Open(context.Background(),
		stackFor(srv, t.TempDir()), nil)
	require.NoError(t, err, "403 on recording.json is not fatal")
	_, ok := b.Recording()
	assert.False(t, ok)

	vals := readAll(t, b, idx)
	require.NotEmpty(t, vals)
	for i, v := range vals {
		require.True(t, math.IsNaN(float64(v)), "sample %d = %v", i, v)
	}
	assert.Equal(t, 1, srv.Requests("recording.json"))
}

func TestStack_ForbiddenRootFailsOpen(t *testing.T) {
	srv := newServer(t, sampleDir)
	srv.SetForbidden("zarr.json", true)

	_, err := tszarr.Open(context.Background(),
		stackFor(srv, t.TempDir()), nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrForbidden)
	assert.NotErrorIs(t, err, store.ErrNotFound)
}

func TestStack_BadSignatureLeavesNoMissingFile(t *testing.T) {
	idx, chunk := firstContinuous(t)
	srv := newServer(t, sampleDir)
	cache := t.TempDir()

	b, err := tszarr.Open(context.Background(), stackFor(srv, cache), nil)
	require.NoError(t, err)

	// Rotate the signature. The signer's seed is under 30 s old, so it
	// does not renew and the chunk read fails with 403.
	srv.SetAuth("other-policy", "other-signature", "other-key")
	readAll(t, b, idx) // reads as NaN, no error

	assert.Positive(t, srv.Requests(chunk))
	err = filepath.WalkDir(cache, func(p string, d fs.DirEntry,
		err error) error {
		require.NoError(t, err)
		assert.False(t, strings.HasSuffix(p, "@missing"),
			"missing record on disk: %s", p)
		return nil
	})
	require.NoError(t, err)
}

func TestStack_RotatedSignatureRenews(t *testing.T) {
	idx, _ := firstContinuous(t)
	srv := newServer(t, sampleDir)
	clk := newClock(time.Now())
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		return respond(&viewerassets.CloudFrontSigning{
			Policy: "p2", Signature: "s2", KeyPairID: "k2",
			PolicyInfo: &viewerassets.PolicyInfo{
				ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
			},
		})
	}}
	s := newSigner(g, "D1", "A1", seedSigning(), clk.Now)
	st := NewStore(srv.URL, t.TempDir(), s, nil)

	b, err := tszarr.Open(context.Background(), st, nil)
	require.NoError(t, err)

	srv.SetAuth("p2", "s2", "k2")
	clk.Advance(time.Minute) // past the renewal cooldown
	vals := readAll(t, b, idx)
	require.NotEmpty(t, vals)
	assert.False(t, math.IsNaN(float64(vals[0])))
	assert.Equal(t, 1, g.Calls())
}

func TestStack_ConcurrentForbiddenRenewsOnce(t *testing.T) {
	srv := newServer(t, sampleDir)
	clk := newClock(time.Now())
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		time.Sleep(20 * time.Millisecond) // let the other 403s arrive
		return respond(&viewerassets.CloudFrontSigning{
			Policy: "p2", Signature: "s2", KeyPairID: "k2",
		})
	}}
	// The seed has no decodable expiry, so only a 403 renews it.
	seed := &viewerassets.CloudFrontSigning{
		Policy: testPolicy, Signature: testSig, KeyPairID: testKeyID,
	}
	s := newSigner(g, "D1", "A1", seed, clk.Now)
	st := NewStore(srv.URL, t.TempDir(), s, nil)

	// Pick some objects that exist.
	var keys []string
	err := filepath.WalkDir(sampleDir, func(p string, d fs.DirEntry,
		err error) error {
		if err != nil || d.IsDir() || len(keys) >= 6 {
			return err
		}
		rel, err := filepath.Rel(sampleDir, p)
		keys = append(keys, filepath.ToSlash(rel))
		return err
	})
	require.NoError(t, err)
	require.Len(t, keys, 6)

	srv.SetAuth("p2", "s2", "k2")
	clk.Advance(time.Minute) // past the renewal cooldown

	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, len(keys))
	)
	for i, key := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = st.Get(context.Background(), key)
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, 1, g.Calls())
	for i, key := range keys {
		assert.NoError(t, errs[i], "key %s", key)
	}
}

func TestStack_MissingKeyRequestedOnce(t *testing.T) {
	_, chunk := firstContinuous(t)
	dir := copyBundle(t)
	require.NoError(t, os.Remove(filepath.Join(dir,
		filepath.FromSlash(chunk))))
	srv := newServer(t, dir)
	st := stackFor(srv, t.TempDir())
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		_, err := st.GetRange(ctx, chunk, 0, 16)
		assert.ErrorIs(t, err, store.ErrNotFound, "read %d", i)
	}
	assert.Equal(t, 1, srv.Requests(chunk))
}

func TestStack_SecondOpenSendsNoRequest(t *testing.T) {
	idx, _ := firstContinuous(t)
	srv := newServer(t, sampleDir)
	cache := t.TempDir()
	ctx := context.Background()

	first, err := tszarr.Open(ctx, stackFor(srv, cache), nil)
	require.NoError(t, err)
	want := readAll(t, first, idx)
	require.Positive(t, srv.TotalRequests())

	srv.ResetCounts()
	second, err := tszarr.Open(ctx, stackFor(srv, cache), nil)
	require.NoError(t, err)
	got := readAll(t, second, idx)

	assert.Equal(t, bits(want), bits(got))
	assert.Zero(t, srv.TotalRequests())
}

func TestStack_UnsignedAsset(t *testing.T) {
	srv := zarrassettest.New(t, sampleDir) // requires empty values
	st := NewStore(srv.URL+"/", t.TempDir(),
		NewSigner(nil, "D1", "A1", nil), nil)

	_, err := tszarr.Open(context.Background(), st, nil)
	require.NoError(t, err)
}

func TestStack_LogsNoQuery(t *testing.T) {
	hook := logtest.NewGlobal()
	old := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetLevel(old)
		hook.Reset()
	})
	srv := newServer(t, sampleDir)

	_, err := tszarr.Open(context.Background(),
		stackFor(srv, t.TempDir()), nil)
	require.NoError(t, err)

	var seen bool
	for _, e := range hook.AllEntries() {
		if !strings.HasPrefix(e.Message, "zarr ") {
			continue
		}
		seen = true
		for _, secret := range []string{testPolicy, testSig, testKeyID,
			"Signature", "Policy", "?"} {
			assert.NotContains(t, e.Message, secret)
		}
	}
	assert.True(t, seen, "no request was logged")
}

func TestCacheDir(t *testing.T) {
	root := t.TempDir()
	got, err := CacheDir(root, "asset-1")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(root, "asset-1"), got)

	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "../x",
		"/abs"} {
		_, err := CacheDir(root, id)
		assert.Error(t, err, "id %q", id)
	}
}

// stubStore returns the same error for every read.
type stubStore struct{ err error }

func (s stubStore) Get(context.Context, string) ([]byte, error) {
	return nil, s.err
}
func (s stubStore) GetRange(context.Context, string, int64, int64,
) ([]byte, error) {
	return nil, s.err
}
func (s stubStore) GetSuffix(context.Context, string, int64) ([]byte,
	error) {
	return nil, s.err
}

func TestForbiddenAsMissing_OtherErrorsPassThrough(t *testing.T) {
	boom := errors.New("boom")
	f := newForbiddenAsMissing(stubStore{err: boom})
	_, err := f.Get(context.Background(), "0/raw/c/0")
	assert.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, store.ErrNotFound)

	f = newForbiddenAsMissing(stubStore{err: store.ErrForbidden})
	_, err = f.GetSuffix(context.Background(), "0/raw/c/0", 8)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.GetSuffix(context.Background(), "zarr.json", 8)
	assert.ErrorIs(t, err, store.ErrForbidden)
}
