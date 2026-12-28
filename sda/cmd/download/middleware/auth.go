// Package middleware provides HTTP middleware for the download service.
package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/ristretto"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jwx-go/jwkfetch/v4"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jws"
	"github.com/lestrrat-go/jwx/v4/jwt"
	"github.com/neicnordic/sensitive-data-archive/cmd/download/config"
	"github.com/neicnordic/sensitive-data-archive/cmd/download/visa"
	"github.com/neicnordic/sensitive-data-archive/internal/audit"
	log "github.com/sirupsen/logrus"
)

// ContextKey is the key used to store auth data in the request context.
const ContextKey = "authContext"

// DatasetLookup is an interface for looking up datasets by user.
// This allows the middleware to populate user datasets without depending on the full database package.
type DatasetLookup interface {
	// GetDatasetIDsByUser returns dataset IDs where the user is the data owner (submission_user).
	GetDatasetIDsByUser(ctx context.Context, user string) ([]string, error)
}

// AuthContext holds the authenticated user's information.
type AuthContext struct {
	// Issuer is the token issuer (from JWT iss claim or configured OIDC issuer for opaque tokens)
	Issuer string
	// Subject is the user identifier from the JWT token or userinfo
	Subject string
	// OwnedDatasets are datasets where the user is the submission_user
	OwnedDatasets []string
	// VisaDatasets are datasets granted by GA4GH visas
	VisaDatasets []string
	// Datasets is the combined (deduplicated) union of OwnedDatasets and VisaDatasets
	Datasets []string
	// Token is the parsed JWT token (nil for opaque token auth)
	Token jwt.Token
	// AuthSource indicates how the user was authenticated ("jwt" or "userinfo")
	AuthSource string
}

// jwksMinRefreshInterval bounds how often the JWKS is refetched on unknown key IDs.
const jwksMinRefreshInterval = time.Minute

// jwksFetchTimeout bounds a JWKS fetch, including reading the response body.
var jwksFetchTimeout = 10 * time.Second

// Authenticator validates JWT tokens.
type Authenticator struct {
	Keyset jwk.Set
	mu     sync.RWMutex

	// jwksURL is the configured JWKS endpoint; empty disables refetching.
	jwksURL string
	// staticKeys holds the keys from jwt.pubkey-path, kept across JWKS refetches.
	staticKeys  jwk.Set
	refreshMu   sync.Mutex
	lastRefresh time.Time
}

// SessionCache holds cached session data using ristretto.
// No mutex needed — ristretto is designed for lock-free concurrent access.
type SessionCache struct {
	cache *ristretto.Cache
}

var (
	// auth is the global authenticator instance.
	auth *Authenticator

	// sessionCache is the in-memory session cache.
	sessionCache *SessionCache

	// tokenCache is the token-keyed cache for non-cookie clients.
	tokenCache *SessionCache

	// legacyCookieName is the old cookie name for dual-read compatibility.
	legacyCookieName = "sda_session_key"
)

// InitAuth initializes the authentication middleware.
// This should be called during application startup.
// It loads JWT public keys from either a local path or remote JWKS URL.
func InitAuth() error {
	// Initialize session cache
	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e6,
		MaxCost:     100000,
		BufferItems: 64,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize session cache: %w", err)
	}
	sessionCache = &SessionCache{cache: cache}

	// Initialize token cache
	tokenCacheInst, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e6,
		MaxCost:     100000,
		BufferItems: 64,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize token cache: %w", err)
	}
	tokenCache = &SessionCache{cache: tokenCacheInst}

	// Initialize authenticator with empty keyset
	auth = &Authenticator{
		Keyset: jwk.NewSet(),
	}

	// Load keys from path or URL
	pubKeyPath := config.JWTPubKeyPath()
	pubKeyURL := config.JWTPubKeyURL()

	if pubKeyPath == "" && pubKeyURL == "" {
		// When allow-opaque is enabled and no JWT keys are configured,
		// all tokens will go through userinfo. This is valid.
		if config.AuthAllowOpaque() {
			log.Warn("no JWT keys configured; all tokens will be treated as opaque")

			return nil
		}

		return errors.New("either jwt.pubkey-path or jwt.pubkey-url must be configured")
	}

	// Load from local path if configured
	if pubKeyPath != "" {
		if err := auth.loadKeysFromPath(pubKeyPath); err != nil {
			return fmt.Errorf("failed to load JWT keys from path: %w", err)
		}
		log.Infof("JWT keys loaded from path: %s", pubKeyPath)
	}

	// Load from URL if configured (can be used in addition to or instead of path)
	if pubKeyURL != "" {
		auth.staticKeys = auth.Keyset
		auth.jwksURL = pubKeyURL
		if err := auth.loadKeysFromURL(pubKeyURL); err != nil {
			return fmt.Errorf("failed to load JWT keys from URL: %w", err)
		}
		// Counts as a refresh, so an unknown kid right after startup does not refetch.
		auth.lastRefresh = time.Now()
		log.Infof("JWT keys loaded from URL: %s", pubKeyURL)
	}

	return nil
}

// loadKeysFromPath loads public keys from a directory containing PEM files.
func (a *Authenticator) loadKeysFromPath(keyPath string) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	root, err := os.OpenRoot(keyPath)
	if err != nil {
		return fmt.Errorf("failed to open key directory %s: %w", keyPath, err)
	}
	defer root.Close()

	return filepath.Walk(keyPath, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if !info.Mode().IsRegular() {
			return nil
		}

		relPath, err := filepath.Rel(keyPath, path)
		if err != nil {
			return fmt.Errorf("failed to compute relative path for %s: %w", path, err)
		}

		log.Debugf("Loading key from file: %s", path)

		keyData, err := root.ReadFile(relPath)
		if err != nil {
			return fmt.Errorf("failed to read key file %s: %w", path, err)
		}

		key, err := jwk.ParseKey(keyData, jwk.WithX509(true))
		if err != nil {
			log.Warnf("failed to parse key from %s: %v (skipping)", path, err)

			return nil
		}

		if err := jwk.AssignKeyID(key); err != nil {
			return fmt.Errorf("failed to assign key ID: %w", err)
		}

		if err := a.Keyset.AddKey(key); err != nil {
			return fmt.Errorf("failed to add key to set: %w", err)
		}

		kid, _ := key.KeyID()
		log.Debugf("Loaded key with ID: %s", kid)

		return nil
	})
}

// loadKeysFromURL fetches keys from a JWKS endpoint and replaces the keyset
// with the static keys plus the fetched ones. On error the keyset is unchanged.
func (a *Authenticator) loadKeysFromURL(jwksURL string) error {
	parsedURL, err := url.ParseRequestURI(jwksURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return fmt.Errorf("invalid JWKS URL: %s", jwksURL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), jwksFetchTimeout)
	defer cancel()

	// The fetcher ignores ctx for the HTTP request, so the client timeout is what bounds a stalled response.
	client := jwkfetch.NewClient()
	keySet, err := client.Fetch(ctx, jwksURL)
	if err != nil {
		return fmt.Errorf("failed to fetch JWKS: %w", err)
	}

	newSet := jwk.NewSet()
	if a.staticKeys != nil {
		if newSet, err = a.staticKeys.Clone(); err != nil {
			return fmt.Errorf("failed to copy static keys: %w", err)
		}
	}

	// Add all keys from the fetched keyset
	it := keySet.All()
	// for it := u.Keyset.Keys(context.Background()); it.Next(context.Background()); {
	for _, v := range it {
		keyID, ok := v.KeyID()
		if !ok || keyID == "" {
			if err := jwk.AssignKeyID(v); err != nil {
				log.Warnf("AssignKeyID failed: %v", err)

				continue
			}
		}
		if err := newSet.AddKey(v); err != nil {
			log.Warnf("failed to add key: %v", err.Error())

			continue
		}
	}

	a.mu.Lock()
	a.Keyset = newSet
	a.mu.Unlock()

	return nil
}

// refreshKeys refetches the JWKS, at most once per jwksMinRefreshInterval.
// Concurrent callers wait for an in-flight refetch instead of starting another.
func (a *Authenticator) refreshKeys() {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()

	if time.Since(a.lastRefresh) < jwksMinRefreshInterval {
		return
	}
	// Set before fetching so a failing endpoint is rate-limited too.
	a.lastRefresh = time.Now()

	if err := a.loadKeysFromURL(a.jwksURL); err != nil {
		log.Warnf("JWKS refresh failed, keeping existing keys: %v", err)

		return
	}
	log.Infof("JWT keys refreshed from URL: %s", a.jwksURL)
}

// hasUnknownKey reports whether err means no key matched because the token's
// kid is not in keys, e.g. after issuer key rotation. A token without kid
// counts as unknown. Other failures (expiry, bad signature with a known kid)
// return false.
func hasUnknownKey(tokenStr string, err error, keys jwk.Set) bool {
	if !errors.Is(err, errNoKeys) && !errors.Is(err, jws.VerificationError()) {
		return false
	}

	msg, parseErr := jws.Parse([]byte(tokenStr))
	if parseErr != nil || len(msg.Signatures()) == 0 {
		return false
	}
	kid, _ := msg.Signatures()[0].ProtectedHeaders().KeyID()
	_, found := keys.LookupKeyID(kid)

	return !found
}

// looksLikeJWT returns true if token has JWT structure:
// 3 dot-separated segments where segments 1+2 base64url-decode into valid JSON objects.
// This avoids misclassifying "dotty" opaque tokens (e.g., Azure AD opaque tokens
// that contain dots but aren't JWTs) as JWT-shaped.
func looksLikeJWT(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	// Both header and payload must be valid base64url-encoded JSON objects
	for _, part := range parts[:2] {
		decoded, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return false
		}
		var obj map[string]any
		if err := json.Unmarshal(decoded, &obj); err != nil {
			return false
		}
	}

	return true
}

var errNoKeys = errors.New("no keys configured for token validation")

// keys returns the current keyset. Refreshes replace the set rather than mutate it.
func (a *Authenticator) keys() jwk.Set {
	a.mu.RLock()
	defer a.mu.RUnlock()

	return a.Keyset
}

// parseJWT verifies the token signature and standard claims against keys.
func parseJWT(tokenStr string, keys jwk.Set) (jwt.Token, error) {
	if keys.Len() == 0 {
		return nil, errNoKeys
	}

	token, err := jwt.Parse(
		[]byte(tokenStr),
		jwt.WithKeySet(keys,
			jws.WithInferAlgorithmFromKey(true),
			jws.WithRequireKid(false),
		),
		jwt.WithValidate(true),
	)
	if err != nil {
		return nil, fmt.Errorf("token validation failed: %w", err)
	}

	return token, nil
}

// verifyJWT validates a JWT token string against the loaded keyset.
// If the token's key is unknown and a JWKS URL is configured, the JWKS is
// refetched (rate-limited) and verification retried once.
func (a *Authenticator) verifyJWT(tokenStr string) (jwt.Token, error) {
	// Judge the failure against the keyset actually used, not one a concurrent refresh swapped in.
	keys := a.keys()
	token, err := parseJWT(tokenStr, keys)
	if err != nil && a.jwksURL != "" && hasUnknownKey(tokenStr, err, keys) {
		a.refreshKeys()
		token, err = parseJWT(tokenStr, a.keys())
	}
	if err != nil {
		return nil, err
	}

	tokenIssuer, ok := token.Issuer()
	if !ok {
		return nil, errors.New("bad issuer")
	}
	// Validate issuer is a valid URI
	iss, err := url.ParseRequestURI(tokenIssuer)
	if err != nil || iss.Hostname() == "" {
		return nil, fmt.Errorf("invalid issuer in token: %v", tokenIssuer)
	}

	// Validate issuer if configured
	if issuer := config.OIDCIssuer(); issuer != "" {
		if tokenIssuer != issuer && tokenIssuer != strings.TrimSuffix(issuer, "/") {
			return nil, fmt.Errorf("invalid issuer: got %s, expected %s", tokenIssuer, issuer)
		}
	}

	// Validate audience if configured
	if audience := config.OIDCAudience(); audience != "" {
		aud, ok := token.Audience()
		if !ok {
			return nil, errors.New("no audience in token")
		}
		found := false
		for _, a := range aud {
			if a == audience {
				found = true

				break
			}
		}
		if !found {
			return nil, errors.New("invalid audience")
		}
	}

	return token, nil
}

// Authenticate verifies a token and returns the parsed JWT.
// This is the legacy method that always tries JWT verification.
func (a *Authenticator) Authenticate(r *http.Request) (jwt.Token, error) {
	tokenStr, _, err := GetToken(r.Header)
	if err != nil {
		return nil, err
	}

	return a.verifyJWT(tokenStr)
}

// authResult holds the result of structure-based authentication.
type authResult struct {
	Issuer     string
	Subject    string
	AuthSource string
	Token      jwt.Token
}

// authenticateStructureBased performs structure-based authentication.
// JWT-shaped tokens are validated locally; opaque tokens go through userinfo.
func authenticateStructureBased(rawToken string, userinfoClient *visa.UserinfoClient) (*authResult, error) {
	if looksLikeJWT(rawToken) {
		// JWT-shaped: MUST validate locally, no userinfo fallback
		token, err := auth.verifyJWT(rawToken)
		if err != nil {
			return nil, fmt.Errorf("jwt validation failed: %w", err)
		}

		iss, ok := token.Issuer()
		if !ok {
			return nil, errors.New("failed to extract issuer")
		}
		sub, ok := token.Subject()
		if !ok {
			return nil, errors.New("failed to extract issuer")
		}

		return &authResult{
			Issuer:     iss,
			Subject:    sub,
			AuthSource: "jwt",
			Token:      token,
		}, nil
	}

	// Opaque token
	if !config.AuthAllowOpaque() {
		return nil, errors.New("opaque tokens not allowed")
	}

	// Userinfo fallback for opaque tokens only
	if userinfoClient == nil {
		return nil, errors.New("userinfo client not configured for opaque token auth")
	}

	userinfo, err := userinfoClient.FetchUserinfo(rawToken)
	if err != nil || userinfo.Sub == "" {
		if err != nil {
			return nil, fmt.Errorf("userinfo failed: %w", err)
		}

		return nil, errors.New("userinfo returned empty subject")
	}

	// For opaque tokens, issuer comes from configured OIDC issuer
	issuer := config.OIDCIssuer()

	return &authResult{
		Issuer:     issuer,
		Subject:    userinfo.Sub,
		AuthSource: "userinfo",
		Token:      nil,
	}, nil
}

// resolveUserinfoClient returns a UserinfoClient for opaque token exchange.
// It prefers the visa validator's client, falling back to standalone discovery.
func resolveUserinfoClient(visaValidator *visa.Validator) *visa.UserinfoClient {
	if visaValidator != nil {
		return visaValidator.UserinfoClient()
	}

	userinfoURL := config.VisaUserinfoURL()
	if userinfoURL == "" && config.OIDCIssuer() != "" {
		if discovered, err := visa.DiscoverUserinfoURL(config.OIDCIssuer(), time.Duration(config.VisaHTTPTimeout())*time.Second); err == nil {
			userinfoURL = discovered
		}
	}

	if userinfoURL != "" {
		if uc, err := visa.NewUserinfoClient(userinfoURL, time.Duration(config.VisaCacheUserinfoTTL())*time.Second, time.Duration(config.VisaHTTPTimeout())*time.Second); err == nil {
			return uc
		}
	}

	log.Warn("auth.allow-opaque is enabled but no userinfo client could be created (configure visa.userinfo-url or oidc.issuer)")

	return nil
}

// TokenMiddleware performs access token verification and validation.
// The authenticated user's subject is stored in the request context.
// If db is provided and allow-all-data is disabled, the user's datasets are populated from the database.
// If visaValidator is provided, GA4GH visa-based access is also computed based on permission.model.
func TokenMiddleware(db DatasetLookup, visaValidator *visa.Validator, auditLogger audit.Logger) gin.HandlerFunc {
	// Determine userinfo client for opaque token support.
	var userinfoClient *visa.UserinfoClient
	if config.AuthAllowOpaque() {
		userinfoClient = resolveUserinfoClient(visaValidator)
	}

	auditDenied := func(c *gin.Context, status int) {
		auditLogger.Log(c.Request.Context(), audit.Event{
			Event:         audit.EventDenied,
			CorrelationID: c.GetString("correlationId"),
			Path:          c.Request.URL.Path,
			HTTPStatus:    status,
		})
	}

	return func(c *gin.Context) {
		// Check for cached session (try configured name, then legacy name)
		sessionCookie, err := c.Cookie(config.SessionName())
		if err != nil || sessionCookie == "" {
			// Try legacy cookie name for compatibility with sda-cli
			sessionCookie, _ = c.Cookie(legacyCookieName)
		}
		if sessionCookie != "" {
			if authCtx, exists := sessionCache.Get(sessionCookie); exists {
				log.Debug("session found in cache")
				c.Set(ContextKey, authCtx)
				c.Next()

				return
			}
		}

		// Extract raw token
		rawToken, _, err := GetToken(c.Request.Header)
		if err != nil {
			c.Header("Content-Type", "application/problem+json")
			c.JSON(http.StatusUnauthorized, gin.H{
				"title":  "Unauthorized",
				"status": http.StatusUnauthorized,
				"detail": "Missing, invalid, or expired bearer token.",
			})
			auditDenied(c, http.StatusUnauthorized)
			c.Abort()

			return
		}

		// Check token cache
		tokenKey := sha256Hex(rawToken)
		if cached, exists := tokenCache.Get(tokenKey); exists {
			log.Debug("token cache hit")
			c.Set(ContextKey, cached)
			c.Next()

			return
		}

		permModel := config.PermissionModel()
		needsVisa := visaValidator != nil && (permModel == "visa" || permModel == "combined")

		// Authenticate: structure-based if visa support is active, legacy otherwise
		var authCtx AuthContext
		if needsVisa || config.AuthAllowOpaque() { // nolint:nestif
			result, authErr := authenticateStructureBased(rawToken, userinfoClient)
			if authErr != nil {
				log.Debugf("authentication failed: %v", authErr)
				if isUpstreamTimeout(authErr) {
					abortUpstreamTimeout(c, auditDenied)

					return
				}
				c.Header("Content-Type", "application/problem+json")
				c.JSON(http.StatusUnauthorized, gin.H{
					"title":  "Unauthorized",
					"status": http.StatusUnauthorized,
					"detail": "Missing, invalid, or expired bearer token.",
				})
				auditDenied(c, http.StatusUnauthorized)
				c.Abort()

				return
			}
			authCtx = AuthContext{
				Issuer:     result.Issuer,
				Subject:    result.Subject,
				Token:      result.Token,
				AuthSource: result.AuthSource,
			}
		} else {
			// Legacy JWT-only auth
			token, authErr := auth.Authenticate(c.Request)
			if authErr != nil {
				log.Debugf("authentication failed: %v", authErr)
				c.Header("Content-Type", "application/problem+json")
				c.JSON(http.StatusUnauthorized, gin.H{
					"title":  "Unauthorized",
					"status": http.StatusUnauthorized,
					"detail": "Missing, invalid, or expired bearer token.",
				})
				auditDenied(c, http.StatusUnauthorized)
				c.Abort()

				return
			}

			iss, ok := token.Issuer()
			if !ok {
				auditDenied(c, http.StatusUnauthorized)
				c.Abort()

				return
			}
			subj, ok := token.Subject()
			if !ok {
				auditDenied(c, http.StatusUnauthorized)
				c.Abort()

				return
			}
			authCtx = AuthContext{
				Issuer:     iss,
				Subject:    subj,
				Token:      token,
				AuthSource: "jwt",
			}
		}

		skipCache := false

		// Populate owned datasets (ownership model)
		if db != nil && !config.JWTAllowAllData() && (permModel == "ownership" || permModel == "combined") {
			datasets, err := db.GetDatasetIDsByUser(c.Request.Context(), authCtx.Subject)
			if err != nil {
				log.Warnf("failed to get datasets for user %s: %v", authCtx.Subject, err)
			} else {
				authCtx.OwnedDatasets = datasets
			}
		}

		// Populate visa datasets
		var visaMinExpiry *time.Time
		if needsVisa { // nolint:nestif
			visaResult, minExp, visaErr := processVisas(c.Request.Context(), visaValidator, authCtx, rawToken)
			if visaErr != nil {
				log.Warnf("visa processing failed: %v", visaErr)
				if permModel == "visa" {
					if isUpstreamTimeout(visaErr) {
						abortUpstreamTimeout(c, auditDenied)

						return
					}

					c.Header("Content-Type", "application/problem+json")
					c.JSON(http.StatusUnauthorized, gin.H{
						"title":  "Unauthorized",
						"status": http.StatusUnauthorized,
						"detail": "Visa validation failed.",
					})
					auditDenied(c, http.StatusUnauthorized)
					c.Abort()

					return
				}
				// Combined mode: continue with ownership only, but don't cache
				skipCache = true
			} else {
				authCtx.VisaDatasets = visaResult.Datasets
				visaMinExpiry = minExp
				// A visa whose key lookup failed may verify on the next request
				// (key rotation, JWKS outage), so don't pin the result in a session.
				skipCache = skipCache || visaResult.KeyLookupFailed
			}
		}

		// Merge datasets (deduplicated union)
		authCtx.Datasets = mergeDatasets(authCtx.OwnedDatasets, authCtx.VisaDatasets)

		// Create session and token cache entries
		if !skipCache {
			tokenExp := tokenExpiry(authCtx)
			cacheTTL := computeCacheTTL(tokenExp, visaMinExpiry)

			// Guard against zero or negative TTL (expired token/visa)
			// Ristretto's behavior with TTL=0 is undefined, and caching
			// an already-expired auth makes no sense.
			if cacheTTL <= 0 {
				log.Debug("skipping cache: computed TTL is zero or negative (token/visa already expired)")
			} else {
				sessionKey := uuid.New().String()
				sessionCache.Set(sessionKey, authCtx, cacheTTL)

				// Set session cookie
				c.SetSameSite(http.SameSiteLaxMode)
				c.SetCookie(
					config.SessionName(),
					sessionKey,
					int(cacheTTL.Seconds()),
					"/",
					config.SessionDomain(),
					config.SessionSecure(),
					config.SessionHTTPOnly(),
				)

				// Token-keyed cache
				tokenCache.Set(tokenKey, authCtx, cacheTTL)
			}
		}

		// Store in request context
		c.Set(ContextKey, authCtx)
		log.Debugf("authentication successful for subject: %s (datasets: %d)", authCtx.Subject, len(authCtx.Datasets))

		c.Next()
	}
}

// GetToken extracts the access token from request headers.
// Supports both Authorization: Bearer and X-Amz-Security-Token headers.
func GetToken(headers http.Header) (string, int, error) {
	// Check X-Amz-Security-Token header first (for S3 compatibility)
	if token := headers.Get("X-Amz-Security-Token"); token != "" {
		return token, 0, nil
	}

	// Check Authorization header
	authHeader := headers.Get("Authorization")
	if authHeader == "" {
		return "", http.StatusUnauthorized, errors.New("access token must be provided")
	}

	// Check Bearer scheme
	parts := strings.Split(authHeader, " ")
	if len(parts) != 2 {
		return "", http.StatusBadRequest, errors.New("invalid authorization header format")
	}

	if !strings.EqualFold(parts[0], "Bearer") {
		return "", http.StatusBadRequest, errors.New("authorization scheme must be bearer")
	}

	return parts[1], 0, nil
}

// GetAuthContext retrieves the auth context from a gin context.
func GetAuthContext(c *gin.Context) (AuthContext, bool) {
	val, exists := c.Get(ContextKey)
	if !exists {
		return AuthContext{}, false
	}

	authCtx, ok := val.(AuthContext)

	return authCtx, ok
}

// Session cache methods

// Get retrieves a value from the session cache.
func (sc *SessionCache) Get(key string) (AuthContext, bool) {
	val, found := sc.cache.Get(key)
	if !found {
		return AuthContext{}, false
	}

	authCtx, ok := val.(AuthContext)
	if !ok {
		return AuthContext{}, false
	}

	return authCtx, true
}

// Set stores a value in the session cache with the specified TTL.
func (sc *SessionCache) Set(key string, value AuthContext, ttl time.Duration) {
	sc.cache.SetWithTTL(key, value, 1, ttl)
}

// mergeDatasets returns a deduplicated union of two string slices.
func mergeDatasets(a, b []string) []string {
	seen := make(map[string]bool, len(a))
	var result []string

	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			result = append(result, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			result = append(result, s)
		}
	}

	return result
}

// processVisas calls the visa validator and extracts the earliest visa expiry.
// minExp is nil if no accepted visas had an expiry.
func processVisas(ctx context.Context, vv *visa.Validator, authCtx AuthContext, rawToken string) (*visa.VisaResult, *time.Time, error) {
	identity := visa.Identity{Issuer: authCtx.Issuer, Subject: authCtx.Subject}

	visaResult, err := vv.GetVisaDatasets(ctx, identity, rawToken, authCtx.AuthSource)
	if err != nil {
		return nil, nil, err
	}

	if visaResult == nil {
		return &visa.VisaResult{}, nil, nil
	}

	for _, w := range visaResult.Warnings {
		log.Warn(w)
	}

	var minExp *time.Time
	if !visaResult.MinExpiry.IsZero() {
		minExp = &visaResult.MinExpiry
	}

	return visaResult, minExp, nil
}

// isUpstreamTimeout reports whether err comes from a timed-out request to the OIDC provider.
func isUpstreamTimeout(err error) bool {
	var netErr net.Error

	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// abortUpstreamTimeout responds with 504 when the OIDC provider did not answer in time.
func abortUpstreamTimeout(c *gin.Context, auditDenied func(*gin.Context, int)) {
	c.Header("Content-Type", "application/problem+json")
	c.JSON(http.StatusGatewayTimeout, gin.H{
		"title":  "Gateway Timeout",
		"status": http.StatusGatewayTimeout,
		"detail": "The identity provider did not respond in time.",
	})
	auditDenied(c, http.StatusGatewayTimeout)
	c.Abort()
}

// sha256Hex returns the hex-encoded SHA-256 hash of a string.
func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))

	return hex.EncodeToString(h[:])
}

// computeCacheTTL calculates the appropriate cache TTL bounded by token and visa expiry.
//
// Per GA4GH spec, cache TTL must never outlive visa validity:
//
//	JWT + accepted visas:    min(configTTL, token.exp - now, min(visa.exp) - now)
//	JWT + no accepted visas: min(configTTL, token.exp - now)
//	Opaque + accepted visas: min(configTTL, min(visa.exp) - now)
//	Opaque + no accepted visas: configTTL

// tokenExpiry extracts the JWT expiry from the auth context, or nil for opaque tokens.
func tokenExpiry(authCtx AuthContext) *time.Time {
	if authCtx.Token == nil {
		return nil
	}

	exp, _ := authCtx.Token.Expiration()
	if exp.IsZero() {
		return nil
	}

	return &exp
}

func computeCacheTTL(tokenExp *time.Time, visaMinExpiry *time.Time) time.Duration {
	configTTL := time.Duration(config.VisaCacheTokenTTL()) * time.Second
	if configTTL == 0 {
		configTTL = time.Duration(config.SessionExpiration()) * time.Second
	}

	minTTL := configTTL
	now := time.Now()

	// Bound by JWT token expiry if available
	if tokenExp != nil {
		remaining := tokenExp.Sub(now)
		if remaining <= 0 {
			return 0
		}

		if remaining < minTTL {
			minTTL = remaining
		}
	}

	// Bound by earliest visa expiry (GA4GH requirement: never cache beyond visa validity)
	if visaMinExpiry != nil && !visaMinExpiry.IsZero() {
		remaining := visaMinExpiry.Sub(now)
		if remaining <= 0 {
			return 0
		}

		if remaining < minTTL {
			minTTL = remaining
		}
	}

	return minTTL
}
