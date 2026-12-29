package middleware

import (
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jws"
	"github.com/lestrrat-go/jwx/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifyJWT_Audience(t *testing.T) {
	ensureTestConfig(t)

	priv, pub := newKidKeyPair(t, "aud")
	keys := jwk.NewSet()
	require.NoError(t, keys.AddKey(pub))
	a := &Authenticator{Keyset: keys, staticKeys: keys}

	for _, tc := range []struct {
		name    string
		aud     []string
		wantErr string
	}{
		{name: "allowed audience", aud: []string{"test"}},
		{name: "allowed audience among others", aud: []string{"other", "test"}},
		{name: "other audience", aud: []string{"other"}, wantErr: "token audience not valid"},
		{name: "no audience", wantErr: "failed to get audience from token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := jwt.New()
			require.NoError(t, token.Set(jwt.IssuerKey, "https://issuer.example"))
			require.NoError(t, token.Set(jwt.SubjectKey, "user"))
			require.NoError(t, token.Set(jwt.ExpirationKey, time.Now().Add(time.Hour)))
			if tc.aud != nil {
				require.NoError(t, token.Set(jwt.AudienceKey, tc.aud))
			}
			headers := jws.NewHeaders()
			require.NoError(t, headers.Set(jwk.KeyIDKey, "aud"))
			signed, err := jwt.Sign(token, jwt.WithKey(jwa.RS256(), priv, jws.WithProtectedHeaders(headers)))
			require.NoError(t, err)

			_, err = a.verifyJWT(string(signed))
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.wantErr)
			}
		})
	}
}
