package userauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jwx-go/jwkfetch/v4"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jws"
	"github.com/lestrrat-go/jwx/v4/jwt"
)

// Authenticator is an interface that takes care of authenticating users to the
// S3 proxy. It contains only one method, Authenticate.
type Authenticator interface {
	// Authenticate inspects an http.Request and returns nil if the user is
	// authenticated, otherwise an error is returned.
	Authenticate(r *http.Request) (jwt.Token, error)
}

// ValidateFromToken is an Authenticator that reads the public key from
// supplied file
type ValidateFromToken struct {
	Keyset jwk.Set
}

// NewValidateFromToken returns a new ValidateFromToken, reading the key from
// the supplied file.
func NewValidateFromToken(keyset jwk.Set) *ValidateFromToken {
	return &ValidateFromToken{keyset}
}

// Authenticate verifies that the token included in the http.Request is valid
func (u *ValidateFromToken) Authenticate(r *http.Request) (jwt.Token, error) {
	// Verify signature by parsing the token with the given key
	if u == nil {
		return nil, errors.New("error validating token keyset")
	}

	var tokenStr string
	switch {
	case r.Header.Get("X-Amz-Security-Token") != "":
		tokenStr = r.Header.Get("X-Amz-Security-Token")
	case r.Header.Get("Authorization") != "":
		authStr := r.Header.Get("Authorization")

		headerParts := strings.Split(authStr, " ")
		if headerParts[0] != "Bearer" {
			return nil, errors.New("authorization scheme must be bearer")
		}
		if len(headerParts) != 2 || headerParts[1] == "" {
			return nil, errors.New("token string is missing from authorization header")
		}

		tokenStr = headerParts[1]

	default:
		return nil, errors.New("no access token supplied")
	}

	if tokenStr == "" {
		return nil, errors.New("no access token supplied")
	}

	token, err := jwt.Parse([]byte(tokenStr), jwt.WithKeySet(u.Keyset, jws.WithInferAlgorithmFromKey(true)), jwt.WithValidate(true))
	if err != nil {
		return nil, fmt.Errorf("signed token not valid: %w", err)
	}

	issuer, ok := token.Issuer()
	if !ok {
		return nil, errors.New("failed to get issuer from token")
	}

	iss, err := url.ParseRequestURI(issuer)
	if err != nil || iss.Hostname() == "" {
		return nil, fmt.Errorf("failed to get issuer hostname from token (%v)", iss)
	}

	tokenAudiences, ok := token.Audience()
	if !ok {
		return nil, errors.New("failed to get audience from token")
	}

	validAud := false
	for _, tokenAud := range tokenAudiences {
		if slices.Contains(allowedAudiences, tokenAud) {
			validAud = true

			break
		}
	}

	if !validAud {
		return nil, errors.New("token audience not valid")
	}

	return token, nil
}

// ReadAndAddJwtPubKeyFromPath adds the public keys in the files under
// jwtPubKeyPath to the keyset used to verify JWT signatures.
func (u *ValidateFromToken) ReadAndAddJwtPubKeyFromPath(jwtPubKeyPath string) error {
	err := filepath.Walk(jwtPubKeyPath,
		func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				keyBytes, err := os.ReadFile(filepath.Join(filepath.Clean(jwtPubKeyPath), info.Name()))
				if err != nil {
					return fmt.Errorf("key file error: %v", err)
				}

				err = u.AddJwtPubKeyFromBytes(keyBytes)
				if err != nil {
					return err
				}
			}

			return nil
		})
	if err != nil {
		return fmt.Errorf("failed to get public key files (%v)", err)
	}

	return nil
}

// AddJwtPubKeyFromBytes adds a PEM encoded public key to the keyset used to
// verify JWT signatures.
func (u *ValidateFromToken) AddJwtPubKeyFromBytes(pubKeyBytes []byte) error {
	key, err := jwk.ParseKey(pubKeyBytes, jwk.WithX509(true))
	if err != nil {
		return fmt.Errorf("failed to parse JWT public key, reason: %v", err)
	}

	if err := jwk.AssignKeyID(key); err != nil {
		return fmt.Errorf("failed to assign JWK key id, reason: %v", err)
	}

	if err := u.Keyset.AddKey(key); err != nil {
		return fmt.Errorf("failed to add JWT key to keyset, reason: %v", err)
	}

	return nil
}

// FetchAndAddJwtPubKeyFromURL fetches the JWKS at jwtPubKeyURL and uses it as
// the keyset for verifying JWT signatures, replacing any keys already loaded.
func (u *ValidateFromToken) FetchAndAddJwtPubKeyFromURL(ctx context.Context, jwtPubKeyURL string) error {
	jwkURL, err := url.ParseRequestURI(jwtPubKeyURL)
	if err != nil || jwkURL.Scheme == "" || jwkURL.Host == "" {
		if err != nil {
			return err
		}

		return fmt.Errorf("jwtpubkeyurl is not a proper URL (%s)", jwkURL)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	client := jwkfetch.NewClient()
	u.Keyset, err = client.Fetch(ctx, jwtPubKeyURL)
	if err != nil {
		return fmt.Errorf("jwk.Fetch failed (%v) for %s", err, jwtPubKeyURL)
	}

	it := u.Keyset.All()
	for _, v := range it {
		keyID, ok := v.KeyID()
		if !ok || keyID == "" {
			if err := jwk.AssignKeyID(v); err != nil {
				return fmt.Errorf("AssignKeyID failed: %v", err)
			}
		}
	}

	return nil
}
