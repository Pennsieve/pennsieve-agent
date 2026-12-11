// Package zarrasset reads a timeseries-zarr viewer asset through signed
// CloudFront URLs.
//
// A Signer holds the CloudFront policy, signature, and key pair id of one
// asset and renews them from the Pennsieve API before they expire. NewStore
// (stack.go) combines a Signer with an HTTP store and a disk cache that a
// timeseries-zarr-go reader can open. The package has no knowledge of sqlite
// or gRPC.
package zarrasset

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/viewerassets"
)

const (
	// refreshMargin is how long before the policy expires that Query
	// asks the API for new signing.
	refreshMargin = 5 * time.Minute

	// renewalCooldown is the shortest time between two renewals that a
	// 403 answer triggers.
	renewalCooldown = 30 * time.Second
)

// AssetGetter returns one viewer asset together with fresh CloudFront
// signing. The pennsieve-go PackageService implements it.
type AssetGetter interface {
	GetViewerAsset(ctx context.Context, datasetID, assetID string,
	) (*viewerassets.GetViewerAssetResponse, error)
}

// Signer supplies the CloudFront query parameters for the requests of one
// asset. It renews the signing when it is about to expire, and when the
// server answers 403. A Signer is safe for concurrent use.
type Signer struct {
	get       AssetGetter
	datasetID string
	assetID   string
	now       func() time.Time

	mu sync.Mutex
	// signing is the current signing. It is nil for an unsigned asset.
	signing *viewerassets.CloudFrontSigning
	// expiry is when the current signing expires, valid when hasExpiry.
	expiry    time.Time
	hasExpiry bool
	// renewedAt is when the signing was seeded or last renewed.
	renewedAt time.Time
	// renewed is true once the signing has come from a renewal rather
	// than the seed.
	renewed bool
}

// NewSigner returns a Signer for the asset. seed is the signing that came
// with the asset listing. A nil seed marks an asset that needs no signing:
// Query then returns no values and OnForbidden returns false.
func NewSigner(get AssetGetter, datasetID, assetID string,
	seed *viewerassets.CloudFrontSigning) *Signer {
	return newSigner(get, datasetID, assetID, seed, time.Now)
}

func newSigner(get AssetGetter, datasetID, assetID string,
	seed *viewerassets.CloudFrontSigning, now func() time.Time) *Signer {
	s := &Signer{
		get:       get,
		datasetID: datasetID,
		assetID:   assetID,
		now:       now,
	}
	s.set(seed)
	return s
}

// set installs a signing and records when it started and when it expires.
// The caller holds mu or owns the Signer exclusively.
func (s *Signer) set(sg *viewerassets.CloudFrontSigning) {
	s.signing = sg
	s.renewedAt = s.now()
	s.expiry, s.hasExpiry = SigningExpiry(sg)
}

// Query returns the signing parameters to add to a request. It renews the
// signing first when it expires within refreshMargin. Callers that wait
// for the lock reuse the renewal of the first one. A renewal error is
// returned, so the read that needs the signing fails.
func (s *Signer) Query(ctx context.Context) (url.Values, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signing == nil {
		return url.Values{}, nil
	}
	if s.hasExpiry && !s.now().Before(s.expiry.Add(-refreshMargin)) {
		if err := s.renew(ctx); err != nil {
			return nil, err
		}
	}
	return url.Values{
		"Policy":      {s.signing.Policy},
		"Signature":   {s.signing.Signature},
		"Key-Pair-Id": {s.signing.KeyPairID},
	}, nil
}

// OnForbidden handles a 403 answer. It renews the signing and returns true
// so that the request is sent again. It never renews more than once per
// renewalCooldown, so a request for an object that does not exist asks the
// API at most once per cooldown. Within the cooldown it returns:
//
//   - true, without an API call, when the signing came from a renewal. A
//     request that was signed before that renewal fails with 403 and
//     needs one more try with the new signing, as when many reads fail
//     together. A request that was signed after it, for an object that
//     does not exist, costs one extra request.
//   - false, when the signing is still the seed, or the asset is
//     unsigned.
func (s *Signer) OnForbidden(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signing == nil {
		return false, nil
	}
	if s.now().Sub(s.renewedAt) < renewalCooldown {
		return s.renewed, nil
	}
	if err := s.renew(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// renew fetches new signing from the API. The caller holds mu. On error the
// old signing stays in place.
func (s *Signer) renew(ctx context.Context) error {
	resp, err := s.get.GetViewerAsset(ctx, s.datasetID, s.assetID)
	if err != nil {
		return fmt.Errorf("renew signing for asset %s: %w", s.assetID, err)
	}
	if resp == nil || resp.CloudFront == nil {
		return fmt.Errorf("renew signing for asset %s: "+
			"response has no cloudfront signing", s.assetID)
	}
	s.set(resp.CloudFront)
	s.renewed = true
	return nil
}

// SigningExpiry returns when a signing expires. It reads the policy, and
// falls back to PolicyInfo.ExpiresAt when the policy does not decode. It
// reports false when neither gives a time.
func SigningExpiry(sg *viewerassets.CloudFrontSigning) (time.Time, bool) {
	if sg == nil {
		return time.Time{}, false
	}
	if t, err := policyExpiry(sg.Policy); err == nil {
		return t, true
	}
	if sg.PolicyInfo != nil && sg.PolicyInfo.ExpiresAt > 0 {
		return time.Unix(sg.PolicyInfo.ExpiresAt, 0), true
	}
	return time.Time{}, false
}

// cloudFrontReplacer reverses the character substitutions that CloudFront
// applies to make base64 safe in a URL.
var cloudFrontReplacer = strings.NewReplacer("-", "+", "_", "=", "~", "/")

// policyExpiry returns the expiry time of a CloudFront custom policy in its
// URL-safe form. It undoes the substitutions of CloudFront (- for +, _ for
// =, ~ for /), decodes the base64 and the JSON, and reads
// Statement[0].Condition.DateLessThan["AWS:EpochTime"].
func policyExpiry(policy string) (time.Time, error) {
	raw, err := base64.StdEncoding.DecodeString(
		cloudFrontReplacer.Replace(policy))
	if err != nil {
		return time.Time{}, fmt.Errorf("decode policy: %w", err)
	}
	var doc struct {
		Statement []struct {
			Condition struct {
				DateLessThan map[string]int64
			}
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return time.Time{}, fmt.Errorf("parse policy: %w", err)
	}
	if len(doc.Statement) == 0 {
		return time.Time{}, errors.New("policy has no statement")
	}
	epoch, ok := doc.Statement[0].Condition.DateLessThan["AWS:EpochTime"]
	if !ok {
		return time.Time{}, errors.New("policy has no AWS:EpochTime")
	}
	return time.Unix(epoch, 0), nil
}
