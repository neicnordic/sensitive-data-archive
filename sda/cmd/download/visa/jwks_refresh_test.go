//go:build visas

package visa

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v4/jwk"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rotIssuer = "https://visa-issuer.example"

// rotatingJWKS serves a mutable JWKS and counts fetches.
type rotatingJWKS struct {
	*httptest.Server
	mu    sync.Mutex
	keys  jwk.Set
	fail  bool
	stall chan struct{} // if set, fetches wait until it is closed
	hits  atomic.Int32
}

func newRotatingJWKS(t *testing.T, keys ...jwk.Key) *rotatingJWKS {
	t.Helper()

	s := &rotatingJWKS{keys: jwk.NewSet()}
	for _, k := range keys {
		s.addKey(t, k)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		s.mu.Lock()
		stall := s.stall
		s.mu.Unlock()
		if stall != nil {
			<-stall
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fail {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.keys)
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *rotatingJWKS) addKey(t *testing.T, k jwk.Key) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NoError(t, s.keys.AddKey(k))
}

// stallFetches makes fetches hang until release is called.
func (s *rotatingJWKS) stallFetches() (release func()) {
	stall := make(chan struct{})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stall = stall

	return sync.OnceFunc(func() { close(stall) })
}

func (s *rotatingJWKS) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fail
}

func newKidKey(t *testing.T, kid string) (*rsa.PrivateKey, jwk.Key) {
	t.Helper()

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pub, err := jwk.Import[jwk.Key](&priv.PublicKey)
	require.NoError(t, err)
	if kid != "" {
		require.NoError(t, pub.Set(jwk.KeyIDKey, kid))
	}

	return priv, pub
}

// newRotationValidator returns a validator trusting rotIssuer at each server's URL.
func newRotationValidator(t *testing.T, maxJWKS int, servers ...*rotatingJWKS) *Validator {
	t.Helper()

	trusted := make([]TrustedIssuer, 0, len(servers))
	for _, s := range servers {
		trusted = append(trusted, TrustedIssuer{ISS: rotIssuer, JKU: s.URL})
	}
	cfg := DefaultConfig()
	cfg.MaxJWKSPerReq = maxJWKS

	return setupValidatorWithPassports(t, nil, trusted, map[string]bool{"EGAD1": true, "EGAD2": true, "EGAD3": true}, cfg)
}

func rotVisa(t *testing.T, priv any, jku, kid, dataset string, exp time.Time) string {
	t.Helper()

	return signVisaJWT(t, priv, jku, kid, rotIssuer, "user-123", baseVisaClaim(dataset), exp)
}

func process(t *testing.T, v *Validator, passport ...string) *VisaResult {
	t.Helper()

	result, err := v.processVisas(context.Background(), Identity{Issuer: rotIssuer, Subject: "user-123"}, passport)
	require.NoError(t, err)

	return result
}

// expireRefreshInterval ends the refetch rate limit and the back-off after a
// failed fetch, as if jwksMinRefreshInterval had passed.
func expireRefreshInterval(v *Validator) {
	v.jwksCache.refreshMu.Lock()
	clear(v.jwksCache.refreshes)
	v.jwksCache.refreshMu.Unlock()
	v.jwksCache.failMu.Lock()
	clear(v.jwksCache.lastFailure)
	v.jwksCache.failMu.Unlock()
}

func TestVisa_UnknownKidRefetchesJWKS(t *testing.T) {
	priv1, pub1 := newKidKey(t, "key-1")
	priv2, pub2 := newKidKey(t, "key-2")
	srv := newRotatingJWKS(t, pub1)
	v := newRotationValidator(t, 10, srv)

	result := process(t, v, rotVisa(t, priv1, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour)))
	require.Equal(t, []string{"EGAD1"}, result.Datasets)
	require.EqualValues(t, 1, srv.hits.Load())

	// Issuer rotates: two visas signed with the new key share one refetch.
	srv.addKey(t, pub2)
	result = process(t, v,
		rotVisa(t, priv2, srv.URL, "key-2", "EGAD2", time.Now().Add(time.Hour)),
		rotVisa(t, priv2, srv.URL, "key-2", "EGAD3", time.Now().Add(time.Hour)),
	)
	assert.ElementsMatch(t, []string{"EGAD2", "EGAD3"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load(), "unknown kid should refetch the JWKS exactly once")
}

func TestVisa_UnknownKidRefetchIsRateLimited(t *testing.T) {
	priv1, pub1 := newKidKey(t, "key-1")
	priv2, pub2 := newKidKey(t, "key-2")
	srv := newRotatingJWKS(t, pub1)
	v := newRotationValidator(t, 10, srv)
	newKeyVisa := rotVisa(t, priv2, srv.URL, "key-2", "EGAD2", time.Now().Add(time.Hour))

	require.Equal(t, []string{"EGAD1"}, process(t, v, rotVisa(t, priv1, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour))).Datasets)

	// Refetch happens, but the issuer has not published key-2 yet.
	result := process(t, v, newKeyVisa)
	assert.Empty(t, result.Datasets)
	assert.True(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load())

	// Within the interval no refetch happens, and the result is still flagged.
	srv.addKey(t, pub2)
	result = process(t, v, newKeyVisa)
	assert.Empty(t, result.Datasets)
	assert.True(t, result.KeyLookupFailed, "a rate-limited refetch must still flag the key lookup failure")
	assert.EqualValues(t, 2, srv.hits.Load(), "refetch within the interval should be rate limited")

	expireRefreshInterval(v)
	result = process(t, v, newKeyVisa)
	assert.Equal(t, []string{"EGAD2"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 3, srv.hits.Load())
}

func TestVisa_FailedRefetchIsFlaggedAndRateLimited(t *testing.T) {
	origLevel := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() { log.SetLevel(origLevel) })
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)

	priv1, pub1 := newKidKey(t, "key-1")
	priv2, _ := newKidKey(t, "key-2")
	srv := newRotatingJWKS(t, pub1)
	v := newRotationValidator(t, 10, srv)
	newKeyVisa := rotVisa(t, priv2, srv.URL, "key-2", "EGAD2", time.Now().Add(time.Hour))

	require.Equal(t, []string{"EGAD1"}, process(t, v, rotVisa(t, priv1, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour))).Datasets)

	srv.setFail(true)
	result := process(t, v, newKeyVisa)
	assert.True(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load())

	// The failed fetch counts against the rate limit.
	result = process(t, v, newKeyVisa)
	assert.True(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load())

	// It does not block visas that the cached keys still verify.
	result = process(t, v, rotVisa(t, priv1, srv.URL, "key-1", "EGAD3", time.Now().Add(time.Hour)))
	assert.Equal(t, []string{"EGAD3"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load())

	for _, e := range hook.AllEntries() {
		assert.NotContains(t, e.Message, newKeyVisa, "logs must not contain the visa")
	}
}

func TestVisa_ColdJWKSFetchFailureIsFlagged(t *testing.T) {
	priv, _ := newKidKey(t, "key-1")
	srv := newRotatingJWKS(t)
	srv.setFail(true)
	v := newRotationValidator(t, 10, srv)

	result := process(t, v, rotVisa(t, priv, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour)))
	assert.Empty(t, result.Datasets)
	assert.True(t, result.KeyLookupFailed)
}

func TestVisa_UnknownKidAfterColdFetchDoesNotRefetch(t *testing.T) {
	_, pub1 := newKidKey(t, "key-1")
	priv2, _ := newKidKey(t, "key-2")
	srv := newRotatingJWKS(t, pub1)
	v := newRotationValidator(t, 10, srv)

	// The JWKS fetched for this request is current, so a refetch would not help.
	result := process(t, v, rotVisa(t, priv2, srv.URL, "key-2", "EGAD1", time.Now().Add(time.Hour)))
	assert.Empty(t, result.Datasets)
	assert.True(t, result.KeyLookupFailed)
	assert.EqualValues(t, 1, srv.hits.Load())
}

func TestVisa_EmptyCachedJWKSRefetches(t *testing.T) {
	priv, pub := newKidKey(t, "key-1")
	srv := newRotatingJWKS(t)
	v := newRotationValidator(t, 10, srv)

	// Cache the issuer's JWKS while it is still empty.
	_, err := v.jwksCache.GetKeySet(rotIssuer, srv.URL, map[string]bool{}, 10)
	require.NoError(t, err)

	srv.addKey(t, pub)
	result := process(t, v, rotVisa(t, priv, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour)))
	assert.Equal(t, []string{"EGAD1"}, result.Datasets)
	assert.EqualValues(t, 2, srv.hits.Load())
}

func TestVisa_KidMismatchVerifiedByOtherKeyDoesNotRefetch(t *testing.T) {
	// jws.WithRequireKid(false) tries every key, so a visa whose kid is not in
	// the JWKS still verifies against a matching key without a refetch.
	priv, pub := newKidKey(t, "")
	srv := newRotatingJWKS(t, pub)
	v := newRotationValidator(t, 10, srv)

	result := process(t, v, rotVisa(t, priv, srv.URL, "unlisted-kid", "EGAD1", time.Now().Add(time.Hour)))
	assert.Equal(t, []string{"EGAD1"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 1, srv.hits.Load())

	// An expired visa of the same shape is a plain rejection (its claims are
	// checked before the JWKS lookup), not a key lookup failure.
	result = process(t, v, rotVisa(t, priv, srv.URL, "unlisted-kid", "EGAD2", time.Now().Add(-time.Hour)))
	assert.Empty(t, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 1, srv.hits.Load())
}

func TestVisa_OtherRejectionsDoNotRefetchOrFlag(t *testing.T) {
	priv1, pub1 := newKidKey(t, "key-1")
	otherPriv, _ := newKidKey(t, "key-1")
	srv := newRotatingJWKS(t, pub1)

	missingBy := baseVisaClaim("EGAD1")
	delete(missingBy, "by")

	for _, tc := range []struct {
		name string
		visa func(jku string) string
	}{
		{"expired", func(jku string) string {
			return rotVisa(t, priv1, jku, "key-1", "EGAD1", time.Now().Add(-time.Hour))
		}},
		{"bad signature with known kid", func(jku string) string {
			return rotVisa(t, otherPriv, jku, "key-1", "EGAD1", time.Now().Add(time.Hour))
		}},
		{"invalid claims", func(jku string) string {
			return signVisaJWT(t, priv1, jku, "key-1", rotIssuer, "user-123", missingBy, time.Now().Add(time.Hour))
		}},
		{"untrusted jku", func(string) string {
			return rotVisa(t, priv1, "https://untrusted.example/jwks", "key-1", "EGAD1", time.Now().Add(time.Hour))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newRotationValidator(t, 10, srv)
			// Warm the JWKS cache so that any fetch below would be a refetch.
			require.Equal(t, []string{"EGAD2"}, process(t, v, rotVisa(t, priv1, srv.URL, "key-1", "EGAD2", time.Now().Add(time.Hour))).Datasets)
			before := srv.hits.Load()

			result := process(t, v, tc.visa(srv.URL))
			assert.Empty(t, result.Datasets)
			assert.False(t, result.KeyLookupFailed)
			assert.Equal(t, before, srv.hits.Load(), "should not refetch the JWKS")
		})
	}
}

func newECKey(t *testing.T, kid string) (*ecdsa.PrivateKey, jwk.Key) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pub, err := jwk.Import[jwk.Key](&priv.PublicKey)
	require.NoError(t, err)
	require.NoError(t, pub.Set(jwk.KeyIDKey, kid))

	return priv, pub
}

func TestVisa_KeyTypeChangeRefetchesJWKS(t *testing.T) {
	rsaPriv, rsaPub := newKidKey(t, "rsa-1")
	ecPriv, ecPub := newECKey(t, "ec-1")
	srv := newRotatingJWKS(t, rsaPub)
	v := newRotationValidator(t, 10, srv)

	require.Equal(t, []string{"EGAD1"}, process(t, v, rotVisa(t, rsaPriv, srv.URL, "rsa-1", "EGAD1", time.Now().Add(time.Hour))).Datasets)

	// The issuer moves from RSA to EC, so no cached key even fits the new visa's alg.
	srv.addKey(t, ecPub)
	result := process(t, v, rotVisa(t, ecPriv, srv.URL, "ec-1", "EGAD2", time.Now().Add(time.Hour)))
	assert.Equal(t, []string{"EGAD2"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load())
}

func TestHasUnknownKey(t *testing.T) {
	rsaPriv, rsaPub := newKidKey(t, "rsa-1")
	otherPriv, _ := newKidKey(t, "rsa-1")
	ecPriv, _ := newECKey(t, "ec-1")
	kidlessPriv, kidlessPub := newKidKey(t, "")
	set := func(keys ...jwk.Key) jwk.Set {
		s := jwk.NewSet()
		for _, k := range keys {
			require.NoError(t, s.AddKey(k))
		}

		return s
	}
	v := &Validator{config: DefaultConfig()}

	for _, tc := range []struct {
		name string
		priv any
		kid  string
		exp  time.Duration
		keys jwk.Set
		want bool
	}{
		{"empty key set", rsaPriv, "rsa-1", time.Hour, set(), true},
		{"new key of another type", ecPriv, "ec-1", time.Hour, set(rsaPub), true},
		{"new key of the same type", otherPriv, "rsa-2", time.Hour, set(rsaPub), true},
		{"bad signature with known kid", otherPriv, "rsa-1", time.Hour, set(rsaPub), false},
		// The kid-less key verifies the signature; only the claims fail.
		{"claims fail after verification", kidlessPriv, "unlisted", -time.Hour, set(kidlessPub), false},
		{"verified", kidlessPriv, "unlisted", time.Hour, set(kidlessPub), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.verifyVisa(rotVisa(t, tc.priv, "https://jku.example", tc.kid, "EGAD1", time.Now().Add(tc.exp)), tc.keys)
			assert.Equal(t, tc.want, hasUnknownKey(err, tc.kid, tc.keys), "err: %v", err)
		})
	}
}

func TestVisa_FailingJKUBacksOff(t *testing.T) {
	priv, pub := newKidKey(t, "key-1")
	srv := newRotatingJWKS(t, pub)
	srv.setFail(true)
	v := newRotationValidator(t, 10, srv)
	passport := []string{
		rotVisa(t, priv, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour)),
		rotVisa(t, priv, srv.URL, "key-1", "EGAD2", time.Now().Add(time.Hour)),
		rotVisa(t, priv, srv.URL, "key-1", "EGAD3", time.Now().Add(time.Hour)),
	}

	// One failed fetch covers the rest of the passport...
	result := process(t, v, passport...)
	assert.Empty(t, result.Datasets)
	assert.True(t, result.KeyLookupFailed, "a skipped fetch must still keep the result out of the caches")
	assert.EqualValues(t, 1, srv.hits.Load(), "visas sharing a failing jku should not each fetch it")

	// ...and the next request, until the back-off ends.
	result = process(t, v, passport...)
	assert.Empty(t, result.Datasets)
	assert.True(t, result.KeyLookupFailed)
	assert.EqualValues(t, 1, srv.hits.Load(), "a failing jku should not be fetched again within the back-off")

	srv.setFail(false)
	expireRefreshInterval(v)
	result = process(t, v, passport...)
	assert.ElementsMatch(t, []string{"EGAD1", "EGAD2", "EGAD3"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srv.hits.Load())
}

func TestVisa_RefetchRespectsMaxJWKSPerRequest(t *testing.T) {
	privA, pubA := newKidKey(t, "a-1")
	privB, pubB := newKidKey(t, "b-1")
	privA2, pubA2 := newKidKey(t, "a-2")
	privB2, pubB2 := newKidKey(t, "b-2")
	srvA := newRotatingJWKS(t, pubA)
	srvB := newRotatingJWKS(t, pubB)
	v := newRotationValidator(t, 1, srvA, srvB)

	// Warm both JWKS caches, one request each.
	require.Len(t, process(t, v, rotVisa(t, privA, srvA.URL, "a-1", "EGAD1", time.Now().Add(time.Hour))).Datasets, 1)
	require.Len(t, process(t, v, rotVisa(t, privB, srvB.URL, "b-1", "EGAD1", time.Now().Add(time.Hour))).Datasets, 1)

	// Both issuers rotate; only one refetch fits in this request.
	srvA.addKey(t, pubA2)
	srvB.addKey(t, pubB2)
	visaA2 := rotVisa(t, privA2, srvA.URL, "a-2", "EGAD2", time.Now().Add(time.Hour))
	visaB2 := rotVisa(t, privB2, srvB.URL, "b-2", "EGAD3", time.Now().Add(time.Hour))

	result := process(t, v, visaA2, visaB2)
	assert.Equal(t, []string{"EGAD2"}, result.Datasets)
	assert.True(t, result.KeyLookupFailed, "the visa from B was not verified, so the result must not be cached")
	assert.EqualValues(t, 2, srvA.hits.Load())
	assert.EqualValues(t, 1, srvB.hits.Load(), "refetch beyond max-jwks-per-request must not happen")

	// The blocked refetch did not use up B's rate limit: the next request
	// (A's visa now comes from the validation cache) refetches B.
	result = process(t, v, visaA2, visaB2)
	assert.ElementsMatch(t, []string{"EGAD2", "EGAD3"}, result.Datasets)
	assert.False(t, result.KeyLookupFailed)
	assert.EqualValues(t, 2, srvB.hits.Load())
}

func TestVisa_ConcurrentUnknownKidShareOneRefetch(t *testing.T) {
	priv1, pub1 := newKidKey(t, "key-1")
	priv2, pub2 := newKidKey(t, "key-2")
	srv := newRotatingJWKS(t, pub1)
	v := newRotationValidator(t, 10, srv)

	require.Equal(t, []string{"EGAD1"}, process(t, v, rotVisa(t, priv1, srv.URL, "key-1", "EGAD1", time.Now().Add(time.Hour))).Datasets)
	srv.addKey(t, pub2)

	const n = 8
	visas := make([]string, n)
	for i := range visas {
		// Distinct visas so that none is served from the validation cache.
		visas[i] = rotVisa(t, priv2, srv.URL, "key-2", "EGAD2", time.Now().Add(time.Hour+time.Duration(i)*time.Second))
	}

	results := make([]*VisaResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			results[i], errs[i] = v.processVisas(context.Background(), Identity{Issuer: rotIssuer, Subject: "user-123"}, []string{visas[i]})
		})
	}
	wg.Wait()

	for i := range n {
		require.NoError(t, errs[i])
		assert.Equal(t, []string{"EGAD2"}, results[i].Datasets, "request %d", i)
		assert.False(t, results[i].KeyLookupFailed, "request %d", i)
	}
	assert.EqualValues(t, 2, srv.hits.Load(), "concurrent unknown kids should share one refetch")
}

func TestVisa_HangingRefetchDoesNotBlockOtherJKUs(t *testing.T) {
	privA, pubA := newKidKey(t, "a-1")
	privA2, _ := newKidKey(t, "a-2")
	privB, pubB := newKidKey(t, "b-1")
	privB2, pubB2 := newKidKey(t, "b-2")
	srvA := newRotatingJWKS(t, pubA)
	srvB := newRotatingJWKS(t, pubB)
	v := newRotationValidator(t, 10, srvA, srvB)

	require.Len(t, process(t, v, rotVisa(t, privA, srvA.URL, "a-1", "EGAD1", time.Now().Add(time.Hour))).Datasets, 1)
	require.Len(t, process(t, v, rotVisa(t, privB, srvB.URL, "b-1", "EGAD1", time.Now().Add(time.Hour))).Datasets, 1)

	// A visa with an unknown kid starts a refetch of A's JWKS, which hangs.
	release := srvA.stallFetches()
	t.Cleanup(release)
	visaA2 := rotVisa(t, privA2, srvA.URL, "a-2", "EGAD2", time.Now().Add(time.Hour))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = v.processVisas(context.Background(), Identity{Issuer: rotIssuer, Subject: "user-123"}, []string{visaA2})
	}()
	require.Eventually(t, func() bool { return srvA.hits.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	// B rotates too; its refetch does not wait for A's.
	srvB.addKey(t, pubB2)
	visaB2 := rotVisa(t, privB2, srvB.URL, "b-2", "EGAD2", time.Now().Add(time.Hour))
	start := time.Now()
	result := process(t, v, visaB2)
	assert.Less(t, time.Since(start), 2*time.Second, "a hanging JWKS fetch for one jku must not block another")
	assert.Equal(t, []string{"EGAD2"}, result.Datasets)

	release()
	<-done
}
