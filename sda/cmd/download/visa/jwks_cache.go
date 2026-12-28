package visa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/dgraph-io/ristretto"
	"github.com/lestrrat-go/jwx/v4/jwk"
	log "github.com/sirupsen/logrus"
)

const maxJWKSResponseSize = 512 * 1024 // 512KB

// jwksMinRefreshInterval bounds how often a JKU is refetched on unknown key IDs.
const jwksMinRefreshInterval = time.Minute

// errKeyLookup marks a visa whose signing key could not be looked up: its JWKS
// fetch failed or was over the per-request limit, or its kid is not in the
// JWKS. A later request may succeed.
var errKeyLookup = errors.New("visa signing key lookup failed")

// JWKSCache caches JWKS fetched from trusted JKU URLs.
// It enforces the trusted issuer allowlist and limits on JKU fetches per request.
type JWKSCache struct {
	trusted    []TrustedIssuer
	cache      *ristretto.Cache
	cacheTTL   time.Duration
	httpClient *http.Client
	mu         sync.RWMutex

	refreshMu sync.Mutex
	refreshes map[string]*jkuRefresh // per normalized JKU, guarded by refreshMu

	failMu      sync.Mutex
	lastFailure map[string]time.Time // per normalized JKU, guarded by failMu
}

// jkuRefresh serializes the refetches of one JKU.
type jkuRefresh struct {
	mu   sync.Mutex // held across a refetch, so concurrent callers share it
	last time.Time  // last refetch attempt, guarded by mu
}

// NewJWKSCache creates a new JWKS cache with the given trusted issuers.
func NewJWKSCache(trusted []TrustedIssuer, cacheTTL, httpTimeout time.Duration) (*JWKSCache, error) {
	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e5,
		MaxCost:     10000,
		BufferItems: 64,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create JWKS cache: %w", err)
	}

	return &JWKSCache{
		trusted:     trusted,
		cache:       cache,
		cacheTTL:    cacheTTL,
		refreshes:   make(map[string]*jkuRefresh),
		lastFailure: make(map[string]time.Time),
		httpClient: &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > 0 && req.URL.Host != via[0].URL.Host {
					return fmt.Errorf("JWKS redirect to different host not allowed: %s", req.URL.Host)
				}
				if len(via) >= 3 {
					return errors.New("too many redirects")
				}

				return nil
			},
		},
	}, nil
}

// GetKeySet returns the JWKS for the given issuer+JKU pair.
// It validates the pair is trusted, checks the cache, and fetches if needed.
// For jwksMinRefreshInterval after a failed fetch of the JKU it fails without
// fetching. The jkuTracker is used to enforce per-request limits on distinct
// JKU fetches.
func (jc *JWKSCache) GetKeySet(issuer, jkuURL string, jkuTracker map[string]bool, maxJKU int) (jwk.Set, error) {
	return jc.keySet(issuer, jkuURL, jkuTracker, maxJKU, false)
}

// RefreshKeySet refetches the JWKS for the given issuer+JKU pair, skipping the
// cache, at most once per jwksMinRefreshInterval per JKU; a failed fetch counts.
// When rate limited it behaves like GetKeySet. Concurrent callers for the same
// JKU wait for an in-flight refetch instead of starting another.
func (jc *JWKSCache) RefreshKeySet(issuer, jkuURL string, jkuTracker map[string]bool, maxJKU int) (jwk.Set, error) {
	return jc.keySet(issuer, jkuURL, jkuTracker, maxJKU, true)
}

func (jc *JWKSCache) keySet(issuer, jkuURL string, jkuTracker map[string]bool, maxJKU int, refresh bool) (jwk.Set, error) {
	// Validate the issuer+JKU pair is trusted
	if !IsTrusted(jc.trusted, issuer, jkuURL) {
		return nil, fmt.Errorf("untrusted issuer+JKU pair: iss=%s, jku=%s", issuer, jkuURL)
	}

	normalizedJKU := NormalizeURL(jkuURL)

	// A JKU fetched earlier in this request is current already.
	refresh = refresh && !jkuTracker[normalizedJKU]

	var r *jkuRefresh
	if refresh {
		r = jc.refreshState(normalizedJKU)
		r.mu.Lock()
		defer r.mu.Unlock()

		refresh = time.Since(r.last) >= jwksMinRefreshInterval
	}

	// Check cache
	if !refresh {
		if val, found := jc.cache.Get(normalizedJKU); found {
			if ks, ok := val.(jwk.Set); ok {
				log.Debugf("JWKS cache hit for %s", normalizedJKU)

				return ks, nil
			}
		}
		// Don't wait on a failing JKU again for every visa and request.
		if jc.failedRecently(normalizedJKU) {
			return nil, fmt.Errorf("%w: JWKS fetch from %s failed less than %s ago", errKeyLookup, normalizedJKU, jwksMinRefreshInterval)
		}
	}

	// Check per-request JKU limit and track attempt BEFORE fetching.
	// This prevents unlimited retry attempts when fetches fail, as failed
	// attempts still count against the limit.
	if !jkuTracker[normalizedJKU] {
		if len(jkuTracker) >= maxJKU {
			return nil, fmt.Errorf("%w: exceeded max JWKS fetches per request (%d)", errKeyLookup, maxJKU)
		}
		// Mark as attempted before fetch to count against limit even on failure
		jkuTracker[normalizedJKU] = true
	}

	if refresh {
		// Set before fetching so a failing endpoint is rate-limited too.
		r.last = time.Now()
	}

	// Fetch JWKS
	keySet, err := jc.fetchJWKS(normalizedJKU)
	if err != nil {
		jc.failMu.Lock()
		jc.lastFailure[normalizedJKU] = time.Now()
		jc.failMu.Unlock()

		return nil, fmt.Errorf("%w: %w", errKeyLookup, err)
	}

	// Cache the result
	jc.cache.SetWithTTL(normalizedJKU, keySet, 1, jc.cacheTTL)
	// ristretto applies sets asynchronously; make the keys visible to the next
	// lookup, including callers waiting on this JKU's refetch.
	jc.cache.Wait()

	return keySet, nil
}

// refreshState returns the refetch state of jku. The trusted list bounds the
// number of JKUs.
func (jc *JWKSCache) refreshState(jku string) *jkuRefresh {
	jc.refreshMu.Lock()
	defer jc.refreshMu.Unlock()

	r, ok := jc.refreshes[jku]
	if !ok {
		r = &jkuRefresh{}
		jc.refreshes[jku] = r
	}

	return r
}

// failedRecently reports whether a fetch of jku failed less than
// jwksMinRefreshInterval ago.
func (jc *JWKSCache) failedRecently(jku string) bool {
	jc.failMu.Lock()
	defer jc.failMu.Unlock()

	return time.Since(jc.lastFailure[jku]) < jwksMinRefreshInterval
}

func (jc *JWKSCache) fetchJWKS(jkuURL string) (jwk.Set, error) {
	jc.mu.RLock()
	defer jc.mu.RUnlock()

	log.Debugf("fetching JWKS from %s", jkuURL)

	req, err := http.NewRequestWithContext(context.Background(), "GET", jkuURL, nil) //nolint:gosec // jkuURL is validated against trusted issuers allowlist before fetch
	if err != nil {
		return nil, fmt.Errorf("failed to create JWKS request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := jc.httpClient.Do(req) //nolint:gosec // jkuURL validated against trusted issuers allowlist
	if err != nil {
		return nil, fmt.Errorf("JWKS fetch failed for %s: %w", jkuURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS fetch returned status %d for %s", resp.StatusCode, jkuURL)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSResponseSize))
	if err != nil {
		return nil, fmt.Errorf("failed to read JWKS response from %s: %w", jkuURL, err)
	}

	keySet, err := jwk.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse JWKS from %s: %w", jkuURL, err)
	}

	log.Debugf("fetched JWKS from %s with %d keys", jkuURL, keySet.Len())

	return keySet, nil
}
