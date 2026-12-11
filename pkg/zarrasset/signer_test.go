package zarrasset

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/viewerassets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Unix(1_800_000_000, 0)

// clock is a settable clock for the injected now function.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock(t time.Time) *clock { return &clock{t: t} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeGetter answers GetViewerAsset from a function and counts the calls.
type fakeGetter struct {
	mu    sync.Mutex
	calls int
	fn    func(n int) (*viewerassets.GetViewerAssetResponse, error)
}

func (g *fakeGetter) GetViewerAsset(_ context.Context, _, _ string,
) (*viewerassets.GetViewerAssetResponse, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	return g.fn(n)
}

func (g *fakeGetter) Calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// encodePolicy builds a CloudFront policy for a resource that expires at
// epoch, in the URL-safe form of CloudFront.
func encodePolicy(resource string, epoch int64) string {
	doc := fmt.Sprintf(`{"Statement":[{"Resource":%q,"Condition":`+
		`{"DateLessThan":{"AWS:EpochTime":%d}}}]}`, resource, epoch)
	enc := base64.StdEncoding.EncodeToString([]byte(doc))
	return strings.NewReplacer("+", "-", "=", "_", "/", "~").Replace(enc)
}

// policyWithAllSubstitutions returns a policy whose URL-safe form holds -,
// ~, and a trailing _, so that decoding it needs all three substitutions.
func policyWithAllSubstitutions(t *testing.T, epoch int64) string {
	t.Helper()
	for i := 0; i < 40; i++ {
		p := encodePolicy("https://x.example/"+strings.Repeat(">?", i)+"*",
			epoch)
		if strings.Contains(p, "-") && strings.Contains(p, "~") &&
			strings.HasSuffix(p, "_") {
			return p
		}
	}
	t.Fatal("no policy with all three substitutions")
	return ""
}

func signing(expires time.Time, tag string) *viewerassets.CloudFrontSigning {
	return &viewerassets.CloudFrontSigning{
		Policy:    encodePolicy("https://x.example/*", expires.Unix()),
		Signature: "sig-" + tag,
		KeyPairID: "kp-" + tag,
	}
}

func respond(sg *viewerassets.CloudFrontSigning,
) (*viewerassets.GetViewerAssetResponse, error) {
	return &viewerassets.GetViewerAssetResponse{CloudFront: sg}, nil
}

func TestPolicyExpiry_AllSubstitutions(t *testing.T) {
	p := policyWithAllSubstitutions(t, 1_900_000_000)
	got, err := policyExpiry(p)
	require.NoError(t, err)
	assert.Equal(t, time.Unix(1_900_000_000, 0), got)
}

func TestPolicyExpiry_Errors(t *testing.T) {
	enc := func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	}
	for name, p := range map[string]string{
		"not base64":    "!!!",
		"not json":      enc("hello"),
		"no statement":  enc(`{"Statement":[]}`),
		"no epoch time": enc(`{"Statement":[{"Condition":{}}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := policyExpiry(p)
			assert.Error(t, err)
		})
	}
}

func TestSigner_QueryReturnsSigning(t *testing.T) {
	clk := newClock(t0)
	g := &fakeGetter{}
	s := newSigner(g, "D1", "A1", signing(t0.Add(time.Hour), "a"), clk.Now)

	q, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "sig-a", q.Get("Signature"))
	assert.Equal(t, "kp-a", q.Get("Key-Pair-Id"))
	assert.Equal(t, signing(t0.Add(time.Hour), "a").Policy, q.Get("Policy"))
	assert.Zero(t, g.Calls())
}

func TestSigner_NoRenewalBeforeMargin(t *testing.T) {
	clk := newClock(t0)
	g := &fakeGetter{}
	s := newSigner(g, "D1", "A1", signing(t0.Add(time.Hour), "a"), clk.Now)

	// One second before expiry minus margin.
	clk.Advance(time.Hour - refreshMargin - time.Second)
	_, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Zero(t, g.Calls())
}

func TestSigner_RenewsInsideMargin(t *testing.T) {
	clk := newClock(t0)
	expires := t0.Add(time.Hour)
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		return respond(signing(expires.Add(time.Hour), "b"))
	}}
	s := newSigner(g, "D1", "A1", signing(expires, "a"), clk.Now)

	clk.Advance(time.Hour - refreshMargin)
	q, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "sig-b", q.Get("Signature"))
	assert.Equal(t, 1, g.Calls())

	// The new signing is good for an hour: no second renewal.
	q, err = s.Query(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "sig-b", q.Get("Signature"))
	assert.Equal(t, 1, g.Calls())
}

func TestSigner_FallsBackToPolicyInfo(t *testing.T) {
	clk := newClock(t0)
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		return respond(signing(t0.Add(48*time.Hour), "b"))
	}}
	seed := &viewerassets.CloudFrontSigning{
		Policy:    "!!!not-a-policy",
		Signature: "sig-a",
		KeyPairID: "kp-a",
		PolicyInfo: &viewerassets.PolicyInfo{
			ExpiresAt: t0.Add(time.Hour).Unix(),
		},
	}
	s := newSigner(g, "D1", "A1", seed, clk.Now)

	_, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Zero(t, g.Calls(), "well before the PolicyInfo expiry")

	clk.Advance(time.Hour - refreshMargin)
	q, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, g.Calls())
	assert.Equal(t, "sig-b", q.Get("Signature"))
}

func TestSigner_UnknownExpiryOnlyRenewsOnForbidden(t *testing.T) {
	clk := newClock(t0)
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		return respond(signing(t0.Add(48*time.Hour), "b"))
	}}
	seed := &viewerassets.CloudFrontSigning{
		Policy: "!!!", Signature: "sig-a", KeyPairID: "kp-a",
	}
	s := newSigner(g, "D1", "A1", seed, clk.Now)

	clk.Advance(24 * time.Hour)
	q, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "sig-a", q.Get("Signature"))
	assert.Zero(t, g.Calls())

	retry, err := s.OnForbidden(context.Background())
	require.NoError(t, err)
	assert.True(t, retry)
	assert.Equal(t, 1, g.Calls())
}

func TestSigner_ConcurrentQueryRenewsOnce(t *testing.T) {
	clk := newClock(t0)
	expires := t0.Add(time.Hour)
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		time.Sleep(20 * time.Millisecond)
		return respond(signing(expires.Add(time.Hour), "b"))
	}}
	s := newSigner(g, "D1", "A1", signing(expires, "a"), clk.Now)
	clk.Advance(time.Hour - time.Minute) // inside the margin

	const n = 20
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		sigs  = make([]string, n)
		errs  = make([]error, n)
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			q, err := s.Query(context.Background())
			errs[i] = err
			if err == nil {
				sigs[i] = q.Get("Signature")
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, 1, g.Calls())
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, "sig-b", sigs[i])
	}
}

func TestSigner_OnForbiddenCooldown(t *testing.T) {
	clk := newClock(t0)
	g := &fakeGetter{fn: func(int) (*viewerassets.GetViewerAssetResponse,
		error) {
		return respond(signing(t0.Add(24*time.Hour), "b"))
	}}
	s := newSigner(g, "D1", "A1", signing(t0.Add(time.Hour), "a"), clk.Now)
	ctx := context.Background()

	// Within 30 s of seeding: no renewal.
	clk.Advance(renewalCooldown - time.Second)
	retry, err := s.OnForbidden(ctx)
	require.NoError(t, err)
	assert.False(t, retry)
	assert.Zero(t, g.Calls())

	// After the cooldown: one renewal and a retry.
	clk.Advance(time.Second)
	retry, err = s.OnForbidden(ctx)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.Equal(t, 1, g.Calls())

	// Within the cooldown of that renewal: a retry with the current
	// signing, but no second renewal.
	clk.Advance(renewalCooldown - time.Second)
	retry, err = s.OnForbidden(ctx)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.Equal(t, 1, g.Calls())

	// After it again: renews.
	clk.Advance(time.Second)
	retry, err = s.OnForbidden(ctx)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.Equal(t, 2, g.Calls())
}

func TestSigner_Unsigned(t *testing.T) {
	g := &fakeGetter{}
	s := NewSigner(g, "D1", "A1", nil)

	q, err := s.Query(context.Background())
	require.NoError(t, err)
	assert.Empty(t, q)

	retry, err := s.OnForbidden(context.Background())
	require.NoError(t, err)
	assert.False(t, retry)
	assert.Zero(t, g.Calls())
}

func TestSigner_RenewalErrors(t *testing.T) {
	boom := errors.New("boom")
	for name, fn := range map[string]func(int) (
		*viewerassets.GetViewerAssetResponse, error){
		"api error": func(int) (*viewerassets.GetViewerAssetResponse,
			error) {
			return nil, boom
		},
		"no cloudfront": func(int) (*viewerassets.GetViewerAssetResponse,
			error) {
			return &viewerassets.GetViewerAssetResponse{}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			clk := newClock(t0)
			g := &fakeGetter{fn: fn}
			s := newSigner(g, "D1", "A1",
				signing(t0.Add(time.Hour), "a"), clk.Now)

			clk.Advance(time.Hour - time.Minute)
			_, err := s.Query(context.Background())
			require.Error(t, err)
			if name == "api error" {
				assert.ErrorIs(t, err, boom)
			}

			clk.Advance(renewalCooldown)
			retry, err := s.OnForbidden(context.Background())
			require.Error(t, err)
			assert.False(t, retry)
		})
	}
}
