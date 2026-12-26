// Package oauth checks the access tokens that clients log in to PostgreSQL with.
package oauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	// clockSkew is how far the clocks of the issuer and this node may differ
	clockSkew = time.Minute
	// keysRefresh is when to ask for new keys, and keysExpire when to stop trusting the old ones. In
	// between, logins go on while the issuer cannot be reached. A key that the issuer withdraws is
	// refused after keysRefresh.
	keysRefresh = 10 * time.Minute
	keysExpire  = 24 * time.Hour
	// keysRetry limits the requests to the issuer. Anybody can send tokens with unknown keys.
	keysRetry = 10 * time.Second
	// fetchTimeout is shorter than the time that the library in PostgreSQL waits for an answer
	fetchTimeout = 5 * time.Second
	maxDocument  = 1 << 20
)

// algorithms are the signatures that FIPS 140-3 approves, without the ones that use a shared secret
var algorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512, jose.ES256, jose.ES384, jose.ES512,
}

// Config says which tokens to accept
type Config struct {
	Issuer   string
	Audience string
	// RequiredScopes must all be in the token
	RequiredScopes []string
	// UsernameClaim holds the identity of the user
	UsernameClaim string
	// CA verifies the server of the issuer, in PEM format. Empty means the CAs of the image.
	CA string
}

func (c Config) equal(other Config) bool {
	return c.Issuer == other.Issuer && c.Audience == other.Audience && c.UsernameClaim == other.UsernameClaim &&
		c.CA == other.CA && slices.Equal(c.RequiredScopes, other.RequiredScopes)
}

// Verifier checks tokens of one issuer
type Verifier struct {
	config Config
	client *http.Client
	now    func() time.Time

	fetching  sync.Mutex // held during requests to the issuer
	attempted time.Time  // when the last one ended

	mutex     sync.Mutex // for the rest
	keys      *jose.JSONWebKeySet
	fetched   time.Time // when keys were received
	lastError error
}

// NewVerifier returns a Verifier. It does not contact the issuer yet.
func NewVerifier(config Config) (*Verifier, error) {
	issuer, err := url.Parse(config.Issuer)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" {
		return nil, errors.New("the issuer must be an https URL")
	}
	if config.Audience == "" || config.UsernameClaim == "" {
		return nil, errors.New("the audience and the claim with the user name are required")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if config.CA != "" {
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM([]byte(config.CA)) {
			return nil, errors.New("the CA of the issuer has no certificate in PEM format")
		}
	}
	return &Verifier{
		config: config,
		now:    time.Now,
		client: &http.Client{
			Timeout:   fetchTimeout,
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true, IdleConnTimeout: 30 * time.Second},
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if request.URL.Scheme != "https" || len(via) > 3 {
					return errors.New("refusing the redirect to " + request.URL.Redacted())
				}
				return nil
			},
		},
	}, nil
}

// Matches tells whether the Verifier was created with the same configuration
func (v *Verifier) Matches(config Config) bool { return v.config.equal(config) }

// Verify returns the identity in the token. If only the authorization fails, for example because of
// the audience, it returns the identity and an error. The token never appears in the error.
func (v *Verifier) Verify(ctx context.Context, token string) (string, error) {
	parsed, err := jwt.ParseSigned(token, algorithms)
	if err != nil {
		return "", errors.New("the token is not a JWT with a supported signature")
	}
	if len(parsed.Headers) != 1 {
		return "", errors.New("the token does not have exactly one signature")
	}
	keys, err := v.findKeys(ctx, parsed.Headers[0].KeyID, parsed.Headers[0].Algorithm)
	if err != nil {
		return "", err
	}
	standard, claims := jwt.Claims{}, map[string]any{}
	verified := false
	for _, key := range keys {
		if parsed.Claims(key, &standard, &claims) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return "", errors.New("the signature of the token is not valid")
	}
	if standard.Issuer != v.config.Issuer {
		return "", fmt.Errorf("the token is from the issuer %q", standard.Issuer)
	}

	identity, err := v.identity(claims)
	if err != nil {
		return "", err
	}
	if standard.Expiry == nil {
		return identity, errors.New("the token has no expiry")
	}
	if err := standard.ValidateWithLeeway(jwt.Expected{Time: v.now()}, clockSkew); err != nil {
		return identity, fmt.Errorf("the token is not valid now: %w", err)
	}
	if !standard.Audience.Contains(v.config.Audience) {
		return identity, fmt.Errorf("the token is for the audience %q", []string(standard.Audience))
	}
	granted := append(words(claims["scope"]), words(claims["scp"])...)
	for _, scope := range v.config.RequiredScopes {
		if !slices.Contains(granted, scope) {
			return identity, fmt.Errorf("the token does not have the scope %q", scope)
		}
	}
	return identity, nil
}

func (v *Verifier) identity(claims map[string]any) (string, error) {
	identity, _ := claims[v.config.UsernameClaim].(string)
	if identity == "" || strings.ContainsFunc(identity, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("the token has no usable claim %q", v.config.UsernameClaim)
	}
	// Some issuers let users enter any address, and only tell here that it was not checked
	if verified, exists := claims["email_verified"]; v.config.UsernameClaim == "email" && exists && verified != true {
		return "", errors.New("the issuer has not verified the email address in the token")
	}
	return identity, nil
}

// words reads a list of scopes. It is a string in most tokens, and an array in some.
func words(claim any) []string {
	switch value := claim.(type) {
	case string:
		return strings.Fields(value)
	case []any:
		result := []string{}
		for _, item := range value {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	}
	return nil
}

// Refresh fetches the keys again when they are old, and returns why there are none that can be used.
// It is meant to be called every few seconds, so that logins rarely have to wait for the issuer.
func (v *Verifier) Refresh(ctx context.Context) error {
	v.mutex.Lock()
	old := v.now().Sub(v.fetched) >= keysRefresh
	v.mutex.Unlock()
	if old {
		v.refresh(ctx)
	}
	return v.usable()
}

// findKeys returns the keys that can have made a signature
func (v *Verifier) findKeys(ctx context.Context, id, algorithm string) ([]any, error) {
	found := v.matching(id, algorithm)
	if len(found) == 0 || v.usable() != nil {
		// The issuer may have a new key
		v.refresh(ctx)
		found = v.matching(id, algorithm)
	}
	if err := v.usable(); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, errors.New("the issuer does not have the key that signed the token")
	}
	return found, nil
}

func (v *Verifier) matching(id, algorithm string) []any {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	found := []any{}
	if v.keys == nil {
		return found
	}
	for _, key := range v.keys.Keys {
		if (id == "" || key.KeyID == id) && (key.Use == "" || key.Use == "sig") &&
			(key.Algorithm == "" || key.Algorithm == algorithm) && key.Valid() && key.IsPublic() {
			found = append(found, key.Key)
		}
	}
	return found
}

func (v *Verifier) usable() error {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	if v.keys != nil && v.now().Sub(v.fetched) < keysExpire {
		return nil
	}
	if v.lastError != nil {
		return fmt.Errorf("no keys from the issuer: %w", v.lastError)
	}
	return errors.New("no keys from the issuer")
}

// refresh keeps the old keys if it fails. Logins with a known key go on in the meantime.
func (v *Verifier) refresh(ctx context.Context) {
	v.fetching.Lock()
	defer v.fetching.Unlock()
	if !v.attempted.IsZero() && v.now().Sub(v.attempted) < keysRetry {
		return // also for those that waited while another one fetched them
	}
	// A login that is cut off must not keep others from getting the keys
	keys, err := v.fetch(context.WithoutCancel(ctx))
	v.attempted = v.now()
	v.mutex.Lock()
	defer v.mutex.Unlock()
	v.lastError = err
	if err == nil {
		v.keys, v.fetched = keys, v.now()
	}
}

func (v *Verifier) fetch(ctx context.Context) (*jose.JSONWebKeySet, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	var discovery struct {
		Issuer  string `json:"issuer"`
		KeysURL string `json:"jwks_uri"`
	}
	if err := v.get(ctx, strings.TrimSuffix(v.config.Issuer, "/")+"/.well-known/openid-configuration", &discovery); err != nil {
		return nil, err
	}
	if discovery.Issuer != v.config.Issuer {
		return nil, fmt.Errorf("the issuer calls itself %q", discovery.Issuer)
	}
	if !strings.HasPrefix(discovery.KeysURL, "https://") {
		return nil, errors.New("the issuer does not offer its keys at an https URL")
	}
	keys := &jose.JSONWebKeySet{}
	if err := v.get(ctx, discovery.KeysURL, keys); err != nil {
		return nil, err
	}
	if len(keys.Keys) == 0 {
		return nil, errors.New("the issuer has no keys")
	}
	return keys, nil
}

func (v *Verifier) get(ctx context.Context, address string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := v.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answers %s", address, response.Status)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDocument)).Decode(into); err != nil {
		return fmt.Errorf("%s: %w", address, err)
	}
	return nil
}
