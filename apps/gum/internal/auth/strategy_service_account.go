package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// EnvServiceAccountKeyVar is the env variable the service_account resolver
// reads for the JSON key file path. It is the only storage this strategy has:
// `gum auth use-service-account <key.json>` validates the file and prints the
// export line rather than writing a keychain entry, and the keychain backend
// (gum-0wv) covers refresh tokens and API keys, not the SA key path. Distinct
// from GOOGLE_APPLICATION_CREDENTIALS so a single host machine can run both
// ADC-backed and SA-backed gum profiles without env crosstalk.
const EnvServiceAccountKeyVar = "GUM_SERVICE_ACCOUNT_KEY"

// ServiceAccountResolver resolves service_account_key credentials by
// loading a Google Cloud service account JSON key file and exchanging the
// signed JWT assertion for an OAuth2 access token via Google's token
// endpoint. Spec §7: service_account is the "long-lived key.json" flow.
//
// Construction validates the key file shape and caches the parsed JWT
// config; Resolve issues one token exchange per Resolve call (the
// underlying oauth2 token source caches until expiry, but we re-bind to
// the requested scopes each time because variants in the catalog declare
// different scope sets).
type ServiceAccountResolver struct {
	// KeyPath is the absolute or relative path to the service-account
	// JSON key file. Populated by NewServiceAccountResolver.
	KeyPath string
	// keyBytes caches the parsed JSON so Resolve does not re-read.
	keyBytes []byte
	// clientEmail is parsed from the JSON for SubjectFingerprint derivation.
	clientEmail string
	// TokenURLOverride lets tests redirect the token exchange away from
	// Google's edge to an httptest server. Empty means use the JSON's
	// token_uri (Google's default oauth2 endpoint).
	TokenURLOverride string

	tokMu    sync.Mutex
	tokCache map[string]*oauth2.Token
}

// NewServiceAccountResolver constructs a resolver from the JSON key file
// at path. The file MUST contain a `type=service_account` JSON document
// matching Google Cloud's downloaded key shape; anything else surfaces
// AUTH_SA_KEY_INVALID.
//
// The constructor reads the file synchronously so an invalid path or
// malformed JSON fails fast at wiring time instead of at first dispatch.
func NewServiceAccountResolver(path string) (*ServiceAccountResolver, error) {
	if strings.TrimSpace(path) == "" {
		return nil, &AuthError{
			Code:             "AUTH_SA_KEY_NOT_CONFIGURED",
			Strategy:         "service_account_key",
			HumanRemediation: "set the GUM_SERVICE_ACCOUNT_KEY env variable to the path of a service-account JSON key file",
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &AuthError{
				Code:             "AUTH_SA_KEY_NOT_FOUND",
				Strategy:         "service_account_key",
				HumanRemediation: fmt.Sprintf("service-account key file %q does not exist; download a new key from Google Cloud Console > IAM > Service Accounts", path),
			}
		}
		return nil, &AuthError{
			Code:             "AUTH_SA_KEY_UNREADABLE",
			Strategy:         "service_account_key",
			HumanRemediation: fmt.Sprintf("could not read service-account key %q: %v", path, err),
		}
	}
	// Probe with empty scopes — the JSON shape check fails the same way
	// regardless of scopes, and we'll re-bind scopes per-Resolve.
	cfg, parseErr := google.JWTConfigFromJSON(data)
	if parseErr != nil {
		return nil, &AuthError{
			Code:             "AUTH_SA_KEY_INVALID",
			Strategy:         "service_account_key",
			HumanRemediation: fmt.Sprintf("service-account key %q is not a valid Google service-account JSON: %v", path, parseErr),
		}
	}
	if cfg.Email == "" {
		return nil, &AuthError{
			Code:             "AUTH_SA_KEY_INVALID",
			Strategy:         "service_account_key",
			HumanRemediation: fmt.Sprintf("service-account key %q has no client_email; download a fresh key", path),
		}
	}
	return &ServiceAccountResolver{
		KeyPath:     path,
		keyBytes:    data,
		clientEmail: cfg.Email,
	}, nil
}

// Resolve mints a Google access token for the requested scopes using the
// cached JSON key. Empty scopes are valid — the token will carry the
// service account's default scope set per Google's default behavior.
func (r *ServiceAccountResolver) Resolve(ctx context.Context, scopes []string) (*Credentials, error) {
	if r == nil || len(r.keyBytes) == 0 {
		return nil, &AuthError{
			Code:             "AUTH_SA_KEY_NOT_CONFIGURED",
			Strategy:         "service_account_key",
			HumanRemediation: "construct ServiceAccountResolver via NewServiceAccountResolver(path) before calling Resolve",
		}
	}
	cacheKey := strings.Join(sortedUniqueScopes(scopes), " ") + "\x00" + r.TokenURLOverride
	r.tokMu.Lock()
	if cached := r.tokCache[cacheKey]; cached != nil && cached.AccessToken != "" &&
		(cached.Expiry.IsZero() || time.Now().Before(cached.Expiry.Add(-30*time.Second))) {
		r.tokMu.Unlock()
		return &Credentials{
			Token:              cached.AccessToken,
			ExpiresAt:          cached.Expiry,
			Scopes:             append([]string{}, scopes...),
			StrategyName:       "service_account_key",
			SubjectFingerprint: serviceAccountFingerprint(r.clientEmail),
		}, nil
	}
	r.tokMu.Unlock()

	cfg, err := google.JWTConfigFromJSON(r.keyBytes, scopes...)
	if err != nil {
		return nil, &AuthError{
			Code:             "AUTH_SA_KEY_INVALID",
			Strategy:         "service_account_key",
			HumanRemediation: fmt.Sprintf("service-account key reparse failed: %v", err),
		}
	}
	if r.TokenURLOverride != "" {
		cfg.TokenURL = r.TokenURLOverride
	}
	tok, err := cfg.TokenSource(ctx).Token()
	if err != nil {
		return nil, &AuthError{
			Code:             "AUTH_SA_TOKEN_EXCHANGE_FAILED",
			Strategy:         "service_account_key",
			HumanRemediation: fmt.Sprintf("service-account token exchange failed: %v", err),
		}
	}
	r.tokMu.Lock()
	if r.tokCache == nil {
		r.tokCache = map[string]*oauth2.Token{}
	}
	r.tokCache[cacheKey] = tok
	r.tokMu.Unlock()
	return &Credentials{
		Token:              tok.AccessToken,
		ExpiresAt:          tok.Expiry,
		Scopes:             append([]string{}, scopes...),
		StrategyName:       "service_account_key",
		SubjectFingerprint: serviceAccountFingerprint(r.clientEmail),
	}, nil
}

// serviceAccountFingerprint produces the spec §10.0.1 SubjectFingerprint
// from the SA client_email. Email is non-secret but already a stable
// per-principal identifier; hashing keeps the audit log shape consistent
// with the other resolvers (which all emit hex digests).
func serviceAccountFingerprint(email string) string {
	// §10.0.1 requires the lower-cased SA email, so two spellings of one
	// principal do not key separate cache entries and tee artifacts.
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:])
}

// NewServiceAccountResolverFromEnv reads GUM_SERVICE_ACCOUNT_KEY and
// constructs a resolver from the path it names. Returns
// AUTH_SA_KEY_NOT_CONFIGURED when the env var is unset so the CLI can
// distinguish "operator forgot to configure" from "config is malformed".
func NewServiceAccountResolverFromEnv() (*ServiceAccountResolver, error) {
	return NewServiceAccountResolver(strings.TrimSpace(os.Getenv(EnvServiceAccountKeyVar)))
}

var _ Resolver = (*ServiceAccountResolver)(nil)
