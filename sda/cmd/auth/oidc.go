package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jwx-go/jwkfetch/v4"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jws"
	"github.com/lestrrat-go/jwx/v4/jwt"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/config"
	log "github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

// OIDCIdentity represents an OIDC user instance
type OIDCIdentity struct {
	User                 string
	Passport             []string
	RawToken             string
	ResignedToken        string
	Fullname             string
	Email                string
	EdupersonEntitlement []string
	ExpDateRaw           string
	ExpDateResigned      string
}

// Configure an OpenID Connect aware OAuth2 client.
func getOidcClient(conf config.OIDCConfig) (oauth2.Config, *oidc.Provider) {
	contx := context.Background()
	provider, err := oidc.NewProvider(contx, conf.Provider)
	if err != nil {
		log.Fatal(err) // nolint # FIXME Fatal should only be called from main
	}

	oauth2Config := oauth2.Config{
		ClientID:     conf.ID,
		ClientSecret: conf.Secret,
		RedirectURL:  conf.RedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "ga4gh_passport_v1 profile email eduperson_entitlement"},
	}

	return oauth2Config, provider
}

// Authenticate with an Oidc client.against OIDC AAI
func authenticateWithOidc(oauth2Config oauth2.Config, provider *oidc.Provider, code string, conf config.OIDCConfig) (OIDCIdentity, error) {
	contx := context.Background()
	defer contx.Done()
	var idStruct OIDCIdentity

	oauth2Token, err := oauth2Config.Exchange(contx, code)
	if err != nil {
		log.Error("Failed to fetch oauth2 code")

		return idStruct, err
	}

	// Extract the Access Token from OAuth2 token.
	rawAccessToken := oauth2Token.AccessToken
	if rawAccessToken == "" {
		log.Error("Failed to extract access token from OAuth2 token")

		return idStruct, err
	}

	// Validate raw token signature and get expiration date
	_, rawExpDate, err := validateToken(rawAccessToken, conf.JwkURL)
	if err != nil {
		return idStruct, fmt.Errorf("could not validate raw jwt against pub key, reason: %v", err)
	}

	var verifier = provider.Verifier(&oidc.Config{ClientID: oauth2Config.ClientID})

	// Parse and verify Access Token payload.
	_, err = verifier.Verify(contx, rawAccessToken)
	if err != nil {
		log.Error("Failed to verify id token")

		return idStruct, err
	}

	// Fetch user information
	userInfo, err := provider.UserInfo(contx, oauth2.StaticTokenSource(oauth2Token))
	if err != nil {
		log.Error("Failed to get userinfo")

		return idStruct, err
	}

	// Extract custom passports, name and email claims
	var claims struct {
		PassportClaim        []string `json:"ga4gh_passport_v1"`
		FullnameClaim        string   `json:"name"`
		EmailClaim           string   `json:"email"`
		EdupersonEntitlement []string `json:"eduperson_entitlement"`
		AcrClaim             string   `json:"acr"`
	}
	if err := userInfo.Claims(&claims); err != nil {
		log.Error("Failed to get custom claims")

		return idStruct, err
	}

	// acr_values is only a request, the provider is free to authenticate the
	// user in a weaker context, so the returned acr has to be verified.
	if len(conf.AcrValues) > 0 {
		acr, err := authenticationContext(contx, verifier, oauth2Token, claims.AcrClaim)
		if err != nil {
			log.Errorf("Could not determine the authentication context for user %s: %v", userInfo.Subject, err)

			return OIDCIdentity{}, err
		}

		if err := verifyAcr(acr, conf.AcrValues); err != nil {
			log.Errorf("Authentication context not accepted for user %s: %v", userInfo.Subject, err)

			return OIDCIdentity{}, err
		}
	}

	idStruct = OIDCIdentity{
		User:                 userInfo.Subject,
		RawToken:             rawAccessToken,
		ResignedToken:        rawAccessToken,
		Passport:             claims.PassportClaim,
		Fullname:             claims.FullnameClaim,
		Email:                claims.EmailClaim,
		EdupersonEntitlement: claims.EdupersonEntitlement,
		ExpDateRaw:           rawExpDate,
		ExpDateResigned:      rawExpDate,
	}

	return idStruct, err
}

// authenticationContext returns the acr the user was authenticated with. The
// claim belongs to the ID token, but not every provider issues it there, so the
// acr from the userinfo response is used as a fallback. The ID token wins when
// both carry one, since that is where the claim is specified to live.
func authenticationContext(ctx context.Context, verifier *oidc.IDTokenVerifier, oauth2Token *oauth2.Token, userinfoAcr string) (string, error) {
	rawIDToken, ok := oauth2Token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		log.Debug("No id token in the token response, using the acr from userinfo")

		return userinfoAcr, nil
	}

	idToken, err := verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return "", fmt.Errorf("could not verify id token: %w", err)
	}

	var claims struct {
		AcrClaim string `json:"acr"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return "", fmt.Errorf("could not read the id token claims: %w", err)
	}

	if claims.AcrClaim == "" {
		log.Debug("The id token carries no acr claim, using the acr from userinfo")

		return userinfoAcr, nil
	}

	log.Debugf("Using the acr from the id token (userinfo reported %q)", userinfoAcr)

	return claims.AcrClaim, nil
}

// ErrAcrNotAccepted is returned when the provider authenticated the user in an
// authentication context that is not one of the configured acr values.
var ErrAcrNotAccepted = errors.New("authentication context not accepted")

// verifyAcr checks that the authentication context class reference returned by
// the provider is one of the required ones. No requirement means anything goes.
func verifyAcr(acr string, required []string) error {
	if len(required) == 0 {
		return nil
	}

	if slices.Contains(required, acr) {
		return nil
	}

	if acr == "" {
		return fmt.Errorf("%w: no acr claim returned, required one of %v", ErrAcrNotAccepted, required)
	}

	return fmt.Errorf("%w: acr %q returned, required one of %v", ErrAcrNotAccepted, acr, required)
}

// Validate raw (OIDC) jwt against public key from jwk. Return parsed jwt and its expiration date.
func validateToken(rawJwt, jwksURL string) (*jwt.Token, string, error) {
	client := jwkfetch.NewClient()
	set, err := client.Fetch(context.Background(), jwksURL)
	if err != nil {
		return nil, "", fmt.Errorf("%s", err.Error())
	}
	it := set.All()
	for _, v := range it {
		keyID, ok := v.KeyID()
		if !ok || keyID == "" {
			if err := jwk.AssignKeyID(v); err != nil {
				return nil, "", fmt.Errorf("AssignKeyID failed: %v", err)
			}
		}
	}
	token, err := jwt.Parse(
		[]byte(rawJwt),
		jwt.WithKeySet(set, jws.WithInferAlgorithmFromKey(true)),
		jwt.WithValidate(true),
		jwt.WithMinDelta(10*time.Second, jwt.ExpirationKey, jwt.IssuedAtKey),
	)
	if err != nil {
		return nil, "", fmt.Errorf("signed token not valid: %s, (token was %s)", err.Error(), rawJwt)
	}

	exp, ok := token.Expiration()
	if !ok {
		return nil, "", errors.New("failed to get expiration from token")
	}

	return &token, exp.Format("2006-01-02 15:04:05"), err
}
