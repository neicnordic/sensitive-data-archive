//go:build visas

package middleware

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jws"
	"github.com/lestrrat-go/jwx/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLooksLikeJWT(t *testing.T) {
	header := map[string]any{"alg": "RS256", "typ": "JWT"}
	payload := map[string]any{"sub": "user", "exp": time.Now().Add(1 * time.Hour).Unix()}

	token := b64JSON(t, header) + "." + b64JSON(t, payload) + ".signature"
	assert.True(t, looksLikeJWT(token))

	opaque := "abc." + base64.RawURLEncoding.EncodeToString([]byte("not-json")) + ".xyz"
	assert.False(t, looksLikeJWT(opaque))
}

func TestAuthenticate_JWTShapedInvalid(t *testing.T) {
	ensureTestConfig(t)

	_, pubA := newKeyPair(t)
	privB, _ := newKeyPair(t)

	keyset := jwk.NewSet()
	require.NoError(t, keyset.AddKey(pubA))

	badToken := signJWT(t, privB, "https://issuer.example", "user-123", time.Now().Add(1*time.Hour))

	auth = &Authenticator{Keyset: keyset}

	_, err := authenticateStructureBased(badToken)
	assert.Error(t, err)
}

func TestAuthenticate_OpaqueTokenRejected(t *testing.T) {
	ensureTestConfig(t)

	for _, token := range []string{
		"opaque-token",
		"abc." + base64.RawURLEncoding.EncodeToString([]byte("not-json")) + ".xyz",
	} {
		_, err := authenticateStructureBased(token)
		assert.EqualError(t, err, "opaque tokens are not accepted", token)
	}
}

func b64JSON(t *testing.T, value any) string {
	t.Helper()

	data, err := json.Marshal(value)
	require.NoError(t, err)

	return base64.RawURLEncoding.EncodeToString(data)
}

func newKeyPair(t *testing.T) (*rsa.PrivateKey, jwk.Key) {
	t.Helper()

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	pub, err := jwk.Import[jwk.Key](&priv.PublicKey)
	require.NoError(t, err)
	require.NoError(t, jwk.AssignKeyID(pub))

	return priv, pub
}

func signJWT(t *testing.T, priv *rsa.PrivateKey, iss, sub string, exp time.Time) string {
	t.Helper()

	token := jwt.New()
	require.NoError(t, token.Set(jwt.IssuerKey, iss))
	require.NoError(t, token.Set(jwt.SubjectKey, sub))
	require.NoError(t, token.Set(jwt.ExpirationKey, exp))
	require.NoError(t, token.Set(jwt.IssuedAtKey, time.Now().Add(-1*time.Minute)))
	require.NoError(t, token.Set(jwt.NotBeforeKey, time.Now().Add(-1*time.Minute)))
	require.NoError(t, token.Set(jwt.AudienceKey, "test"))

	headers := jws.NewHeaders()
	require.NoError(t, headers.Set(jwk.KeyIDKey, "test-key"))

	signed, err := jwt.Sign(token, jwt.WithKey(jwa.RS256(), priv, jws.WithProtectedHeaders(headers)))
	require.NoError(t, err)

	return string(signed)
}
