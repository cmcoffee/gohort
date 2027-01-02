// OAuth2 support for the secure-API credential system, built on snugforge
// apiclient (the same OAuth2 client + pluggable encrypted TokenStore +
// refresh machinery gohort already uses for the LLM API). One `oauth2`
// credential TYPE, grant-driven:
//
//   client_credentials  secret = client_secret      (eBay, most vendor APIs)
//   jwt_bearer          secret = RSA private key     (Google service accts)
//   refresh_token       secret = the refresh token   (public-client refresh)
//
// apiclient owns the token lifecycle: persistent encrypted storage, expiry
// tracking, the built-in refresh_token grant, and re-acquisition on expiry.
// We only supply the NewToken minter for the grants apiclient does not mint
// natively (client_credentials, jwt_bearer) and a TokenStore over the
// secure-API DB so OAuth tokens sit encrypted next to the credentials.

package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/clientcert"
	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/cmcoffee/snugforge/apiclient"
	"github.com/cmcoffee/snugforge/jwcrypt"
)

const (
	// SecureCredOAuth2 mints a Bearer token via c.Grant rather than
	// injecting a static secret.
	SecureCredOAuth2 = "oauth2"

	OAuthGrantClientCredentials = "client_credentials"
	OAuthGrantJWTBearer         = "jwt_bearer"
	OAuthGrantRefreshToken      = "refresh_token"
	// OAuthGrantPassword is the resource-owner password grant: client
	// authentication (client_id + client_secret) PLUS user credentials
	// (username + password). The two secrets live in separate encrypted
	// keys (__secret = client_secret, __password = password); see Option B.
	OAuthGrantPassword = "password"
)

func oauthTokenKey(name string) string { return name + "__oauthtoken" }

// secureOAuthTokenStore implements apiclient.TokenStore over the secure-API
// DB (encrypted via CryptSet), so OAuth access/refresh tokens persist and
// stay encrypted alongside the credential secrets in the same store.
type secureOAuthTokenStore struct{ s *SecureAPI }

func (t secureOAuthTokenStore) Save(name string, a *apiclient.Auth) error {
	t.s.db.CryptSet(secureAPITable, oauthTokenKey(name), a)
	return nil
}
func (t secureOAuthTokenStore) Load(name string) (*apiclient.Auth, error) {
	var a apiclient.Auth
	if !t.s.db.Get(secureAPITable, oauthTokenKey(name), &a) || a.AccessToken == "" && a.RefreshToken == "" {
		return nil, nil // none stored — apiclient acquires via NewToken
	}
	return &a, nil
}
func (t secureOAuthTokenStore) Delete(name string) error {
	t.s.db.Unset(secureAPITable, oauthTokenKey(name))
	return nil
}

// Per-credential apiclient cache. Each oauth2 credential gets one client,
// configured for its grant; invalidated (with its stored token) when the
// credential is saved so config changes take effect.
var (
	oauthClientsMu sync.Mutex
	oauthClients   = map[string]*apiclient.APIClient{}
)

func invalidateOAuthClient(name string) {
	oauthClientsMu.Lock()
	delete(oauthClients, name)
	oauthClientsMu.Unlock()
	if s := Secure(); s != nil && s.ready() {
		s.db.Unset(secureAPITable, oauthTokenKey(name))
	}
}

// oauthClient lazily builds (and caches) the apiclient configured for this
// credential's grant. `secret` is the grant's sensitive material.
func (s *SecureAPI) oauthClient(c SecureCredential, secret string) *apiclient.APIClient {
	oauthClientsMu.Lock()
	defer oauthClientsMu.Unlock()
	key := oauthClientKey(c, secret)
	if ac, ok := oauthClients[key]; ok {
		return ac
	}
	var store apiclient.TokenStore = secureOAuthTokenStore{s: s}
	if c.connection != "" {
		// A connection's token is kept in memory only, under its key: a
		// key given again starts over, and the one before is let go.
		for k := range oauthClients {
			if strings.HasPrefix(k, c.Name+"#") {
				delete(oauthClients, k)
			}
		}
		store = &memoryTokenStore{}
	}
	ac := &apiclient.APIClient{
		ApplicationID:  c.ClientID,
		RefreshPath:    c.TokenURL, // built-in refresh_token grant posts here
		ReacquireToken: true,       // re-mint via NewToken on expiry (cc/jwt carry no refresh token)
	}
	ac.TokenStore = store
	// NewToken acquires the INITIAL token for grants apiclient doesn't mint
	// natively, and is the re-acquire path when a refresh fails.
	ac.NewToken = func(string) (*apiclient.Auth, error) {
		access, refresh, ttl, err := s.mintOAuthGrant(c, secret)
		if err != nil {
			return nil, err
		}
		return &apiclient.Auth{
			AccessToken:  access,
			RefreshToken: refresh,
			Scope:        c.Scope,
			Expires:      time.Now().Add(ttl).Unix(),
		}, nil
	}
	oauthClients[key] = ac
	return ac
}

// oauthClientKey is where a credential's client is cached: a stored
// credential's by its name (saving it invalidates it); a connection's by its
// name and a hash of what it signs in with, so a new key, token address or
// scope never meets the token the old one got.
func oauthClientKey(c SecureCredential, secret string) string {
	if c.connection == "" {
		return c.Name
	}
	h := sha256.Sum256([]byte(c.ClientID + "\x00" + secret + "\x00" + c.TokenURL + "\x00" + c.Scope))
	return c.Name + "#" + hex.EncodeToString(h[:8])
}

// dropConnectionToken lets go of the token a connection's credential got,
// when the service refused it: the next call signs in again.
func dropConnectionToken(c SecureCredential, secret string) {
	if c.connection == "" {
		return
	}
	oauthClientsMu.Lock()
	delete(oauthClients, oauthClientKey(c, secret))
	oauthClientsMu.Unlock()
}

// memoryTokenStore is a connection's token store: in memory, never written.
type memoryTokenStore struct {
	mu   sync.Mutex
	auth map[string]*apiclient.Auth
}

func (m *memoryTokenStore) Save(name string, a *apiclient.Auth) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.auth == nil {
		m.auth = map[string]*apiclient.Auth{}
	}
	cp := *a
	m.auth[name] = &cp
	return nil
}

func (m *memoryTokenStore) Load(name string) (*apiclient.Auth, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.auth[name]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, nil
}

func (m *memoryTokenStore) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.auth, name)
	return nil
}

// mintOAuthGrant performs the token request for the credential's grant and
// returns (access, refresh, ttl). The grant builds the body/auth; response
// parsing is shared. Token endpoint must be https.
func (s *SecureAPI) mintOAuthGrant(c SecureCredential, secret string) (string, string, time.Duration, error) {
	return s.mintOAuthGrantCtx(context.Background(), c, secret)
}

// mintOAuthGrantCtx is mintOAuthGrant under a caller's context, so an admin
// test's Cancel ends the token request instead of leaving it to the request
// timeout. The timeout still applies, nested inside the caller's.
func (s *SecureAPI) mintOAuthGrantCtx(ctx context.Context, c SecureCredential, secret string) (string, string, time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(c.TokenURL) == "" {
		return "", "", 0, fmt.Errorf("oauth credential %q has no token_url", c.Name)
	}
	if !strings.HasPrefix(strings.ToLower(c.TokenURL), "https://") {
		return "", "", 0, fmt.Errorf("oauth token_url for %q must be https", c.Name)
	}
	form := url.Values{}
	basicAuth := false
	switch c.Grant {
	case OAuthGrantClientCredentials:
		form.Set("grant_type", "client_credentials")
		if c.ClientAuth == oauthClientAuthCertificate {
			// The certificate's signed assertion takes the secret's place
			// (RFC 7523 2.2), and the client names itself in the body.
			assertion, err := clientAssertion(c, secret)
			if err != nil {
				return "", "", 0, err
			}
			form.Set("client_id", c.ClientID)
			form.Set("client_assertion_type", clientcert.AssertionType)
			form.Set("client_assertion", assertion)
			break
		}
		basicAuth = true // client_id:client_secret via HTTP Basic (eBay + most)
	case OAuthGrantJWTBearer:
		assertion, err := buildJWTAssertion(c, secret)
		if err != nil {
			return "", "", 0, err
		}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", assertion)
	case OAuthGrantRefreshToken:
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", secret) // secret = the refresh token
		if c.ClientID != "" {
			form.Set("client_id", c.ClientID)
		}
	case OAuthGrantPassword:
		// Resource-owner password grant: client auth (client_id:client_secret
		// via Basic, same as client_credentials) PLUS the user's credentials in
		// the body. secret = client_secret (__secret); the password is the
		// SECOND secret (__password).
		form.Set("grant_type", "password")
		form.Set("username", c.Username)
		pw, ok := s.loadPassword(c.Name)
		if !ok || strings.TrimSpace(pw) == "" {
			return "", "", 0, fmt.Errorf("password grant for %q has no password set: paste it in Administrator > Integrations > API Credentials", c.Name)
		}
		form.Set("password", pw)
		basicAuth = true // client_id:client_secret via HTTP Basic
	default:
		return "", "", 0, fmt.Errorf("unsupported oauth grant %q for %q (use client_credentials | jwt_bearer | refresh_token | password)", c.Grant, c.Name)
	}
	if c.Scope != "" {
		form.Set("scope", c.Scope)
	}

	ctx, cancel := context.WithTimeout(ctx, secureAPIRequestTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if basicAuth && c.ClientID != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.ClientID+":"+secret)))
	}
	resp, err := tokenHTTPClient(c.reachOwner()).Do(req)
	if err != nil {
		return "", "", 0, fmt.Errorf("oauth token request to %s failed: %w", c.TokenURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != 200 {
		// Surface the provider's error verbatim so LLM-assisted setup can
		// read it and fix the config (wrong scope, bad client, etc.).
		return "", "", 0, fmt.Errorf("oauth token endpoint %s returned %d: %s", c.TokenURL, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", "", 0, fmt.Errorf("oauth token response from %s was not JSON: %w", c.TokenURL, err)
	}
	if parsed.AccessToken == "" {
		return "", "", 0, fmt.Errorf("oauth token response from %s had no access_token: %s", c.TokenURL, strings.TrimSpace(string(raw)))
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour // sane default when the provider omits expires_in
	}
	return parsed.AccessToken, parsed.RefreshToken, ttl, nil
}

// oauthClientAuthCertificate is SecureCredential.ClientAuth for a client that
// signs in with a certificate (private key JWT).
const oauthClientAuthCertificate = "private_key_jwt"

// clientAssertion is c's client assertion: signed with the certificate and
// key in secret, for the token endpoint (or jwt_audience, when a provider
// names another), with the jwt_key_id as its kid where the provider looks a
// key up by that rather than by the certificate's thumbprint.
func clientAssertion(c SecureCredential, secret string) (string, error) {
	cert, err := clientcert.Parse(secret)
	if err != nil {
		return "", fmt.Errorf("the certificate for %q: %w", c.Name, err)
	}
	if strings.TrimSpace(c.ClientID) == "" {
		return "", fmt.Errorf("oauth credential %q signs in with a certificate and needs its client_id", c.Name)
	}
	cert.KeyID = strings.TrimSpace(c.JWTKeyID)
	aud := strings.TrimSpace(c.JWTAudience)
	if aud == "" {
		aud = c.TokenURL
	}
	return cert.Assertion(c.ClientID, aud, time.Now())
}

// ClientCertificate is the certificate the named credential signs in with,
// when it signs in with one: for its form to show and offer the public part.
func (s *SecureAPI) ClientCertificate(name string) (clientcert.Cert, bool) {
	c, ok := s.Load(name)
	if !ok || c.Type != SecureCredOAuth2 || c.ClientAuth != oauthClientAuthCertificate {
		return clientcert.Cert{}, false
	}
	secret, ok := s.loadSecret(name)
	if !ok {
		return clientcert.Cert{}, false
	}
	cert, err := clientcert.Parse(secret)
	return cert, err == nil
}

// buildJWTAssertion signs the JWT assertion for the jwt_bearer grant
// (RFC 7523) with jwcrypt. The credential secret is the RSA private key
// (PEM / PKCS8 / JWK, auto-detected). aud defaults to token_url.
func buildJWTAssertion(c SecureCredential, privateKey string) (string, error) {
	key, err := jwcrypt.ParseRSAPrivateKey([]byte(privateKey))
	if err != nil {
		return "", fmt.Errorf("parse jwt signing key for %q: %w", c.Name, err)
	}
	if strings.TrimSpace(c.JWTIssuer) == "" {
		return "", fmt.Errorf("jwt_bearer credential %q needs jwt_issuer (the iss claim)", c.Name)
	}
	aud := strings.TrimSpace(c.JWTAudience)
	if aud == "" {
		aud = c.TokenURL
	}
	now := time.Now()
	claims := map[string]interface{}{
		"iss": c.JWTIssuer,
		"aud": aud,
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	}
	if sub := strings.TrimSpace(c.JWTSubject); sub != "" {
		claims["sub"] = sub
	}
	if c.Scope != "" {
		claims["scope"] = c.Scope
	}
	header := map[string]string{}
	if c.JWTKeyID != "" {
		header["kid"] = c.JWTKeyID
	}
	return jwcrypt.SignRS256(key, claims, header)
}

// oauthSetToken sets the Authorization header on req for an oauth2
// credential via apiclient (cached/refreshed/re-minted as needed) and
// returns the bearer token string so the dispatcher can redact it.
func (s *SecureAPI) oauthSetToken(c SecureCredential, secret string, req *http.Request) (string, error) {
	if err := s.oauthClient(c, secret).SetToken(c.Name, req); err != nil {
		return "", err
	}
	return strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), nil
}

// AuthorizeRequest attaches an OAuth2 bearer token for the named
// credential to req, minting/refreshing it as needed. It's the exported
// entry point for outbound integrations that authenticate with a
// configured SecureAPI credential WITHOUT going through tool dispatch —
// notably the server-side MCP client (see core/mcp_manager.go). Only
// oauth2 credentials are supported; the token is never logged here.
func (s *SecureAPI) AuthorizeRequest(credName string, req *http.Request) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized")
	}
	credName = strings.TrimSpace(credName)
	c, ok := s.Load(credName)
	if !ok {
		return fmt.Errorf("secure-api credential %q not found", credName)
	}
	if c.Disabled {
		return fmt.Errorf("secure-api credential %q is disabled", credName)
	}
	if c.Type != SecureCredOAuth2 {
		return fmt.Errorf("secure-api credential %q is not oauth2", credName)
	}
	// The token goes only where the credential's own allow-list says it may:
	// an MCP server entry could otherwise pair any URL with any OAuth
	// credential and be handed its token.
	if req == nil || req.URL == nil || !urlAllowedByCredential(c, req.URL.String()) {
		u := ""
		if req != nil && req.URL != nil {
			u = req.URL.String()
		}
		return fmt.Errorf("secure-api credential %q does not cover %s: its token is not sent there (add the server to the credential's allowed endpoints)", credName, u)
	}
	secret, ok := s.loadSecret(credName)
	if !ok || secret == "" || secret == "(pending)" {
		return fmt.Errorf("secure-api credential %q has no secret set", credName)
	}
	_, err := s.oauthSetToken(c, secret, req)
	return err
}

// AuthorizeRequestAs signs req with credName as user reaches it: their own
// credential, one lent to them, or a deployment one they may use, of any
// type. It is for a person's own MCP server, which signs in with one of their
// credentials and goes through no tool dispatch, so it is held here to what a
// dispatch would hold it to: the credential's people, its switch, and its
// allow-list, on the address the request is actually for.
//
// Every MCP request is a POST, its reads included, so a credential that
// cannot make one (lent for reads, limited to other methods, or asking before
// writes) is refused rather than half used, and so is a SECURED one, which is
// reached only through the tools bound to it.
func (s *SecureAPI) AuthorizeRequestAs(user, credName string, req *http.Request) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized")
	}
	credName = strings.TrimSpace(credName)
	c, ok := s.Resolve(credName, user)
	if !ok {
		return fmt.Errorf("no API credential named %q that you can use", credName)
	}
	if c.Disabled {
		return s.disabledError(c)
	}
	sess := &ToolSession{Username: user}
	if err := s.callerMayDispatch(c, sess); err != nil {
		return err
	}
	switch {
	case s.EffectiveSecured(c, user):
		return fmt.Errorf("credential %q is SECURED: it is reached only through the tools bound to it, and an MCP server is not one", credName)
	case readOnlyForUser(c, user, ""):
		return fmt.Errorf("credential %q was lent to you for reads, and every MCP request is a POST: ask %s for a read-write share", credName, c.Owner)
	case len(c.AllowedMethods) > 0 && !credSliceHas(c.AllowedMethods, http.MethodPost):
		return fmt.Errorf("credential %q does not allow POST, and every MCP request is one", credName)
	// The key's own setting, not the deployment's ask before writes: MCP
	// servers are outside that switch (SECURITY.md), and the server's tools
	// that change something ask in the chat on their own.
	case c.RequiresConfirm || c.ConfirmWrites:
		return fmt.Errorf("credential %q asks before writes, and every MCP request is a POST, its reads included: the server's tools that change something ask in the chat instead, so turn the credential's asking off to use it here", credName)
	}
	if req == nil || req.URL == nil {
		return fmt.Errorf("no request to sign")
	}
	u := req.URL.String()
	if why := credentialURLTrick(u); why != "" {
		return fmt.Errorf("%s is not sent with credential %q: it has %s", u, credName, why)
	}
	if !urlAllowedByCredential(c, u) {
		return fmt.Errorf("credential %q does not cover %s: its key is not sent there (add the server to the credential's allowed endpoints)", credName, u)
	}
	if deny := urlDeniedByCredential(c, u); deny != "" {
		return fmt.Errorf("%s matches deny pattern %q for credential %q", u, deny, credName)
	}
	ac := &apiCall{s: s, c: c, sess: sess, req: req}
	if !ac.loadSecret() || !ac.authorize() {
		return ac.retErr
	}
	return nil
}

// tokenHTTPClient is the client for a token request: bounded, and it follows
// no redirect. A token request carries the client secret, a password or a
// refresh token, and a 307/308 re-sends that body to wherever it points,
// plain http included; the token URL is the one place it is meant to go.
//
// It dials with the reach of the credential's owner (reach, its
// reachOwner), checked on the address actually dialled as the credential's
// own calls are: never a cloud metadata address, and not the machine gohort
// runs on for somebody who is not an administrator. It had no check on where
// it dialled at all.
func tokenHTTPClient(reach string) *http.Client {
	c := NewBoundedHTTPClient()
	dial := sourcehooks.RecordDialer()
	if ownerReachesThisMachine(reach) {
		dial = sourcehooks.NetworkDialer()
	}
	if tr := sourcehooks.BaseTransport(c.Transport); tr != nil {
		tr.DialContext = dial.DialContext
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return fmt.Errorf("the token endpoint redirected to %s: a token request is not followed off its token URL (set the token URL to the address it redirects to)", req.URL.Host)
	}
	return c
}

// SaveOAuthDraft persists an oauth2 credential's CONFIG without a secret:
// the "Builder scaffolds, admin completes" path. Stored DISABLED (inert,
// not dispatchable) with a "(pending)" secret placeholder so the admin UI
// flags it as needing the secret. The admin pastes the real secret (the
// handler preserves this config) and enables it to go live. Validates the
// config so a malformed draft is rejected up front.
func (s *SecureAPI) SaveOAuthDraft(c SecureCredential) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized")
	}
	if !validCredName(c.Name) {
		return fmt.Errorf("name must be lowercase letters/digits/underscores only, with no \"__\"")
	}
	c.Type = SecureCredOAuth2
	c.Disabled = true // inert until the admin adds the secret + enables
	switch c.Grant {
	case OAuthGrantClientCredentials, OAuthGrantJWTBearer, OAuthGrantRefreshToken, OAuthGrantPassword:
	case "authorization_code":
		if err := checkAuthCodeConfig(c); err != nil {
			return err
		}
		c.CredScope = "per_user" // each person connects their own account
	default:
		return fmt.Errorf("draft needs a grant: client_credentials, jwt_bearer, refresh_token, password, or authorization_code")
	}
	if strings.TrimSpace(c.TokenURL) == "" || !strings.HasPrefix(strings.ToLower(c.TokenURL), "https://") {
		return fmt.Errorf("draft needs an https token_url")
	}
	// What every save asks (checkConfig, SaveAPIDraft): no cloud metadata
	// address, and not the machine gohort runs on for a drafter who is not an
	// administrator, its token URL included.
	if err := s.metadataRefusal(c); err != nil {
		return err
	}
	if err := thisMachineRefusal(c); err != nil {
		return err
	}
	if strings.TrimSpace(c.BaseURL) == "" && strings.TrimSpace(c.AllowedURLPattern) == "" {
		return fmt.Errorf("draft needs a base_url (e.g. https://api.ebay.com) or an allowed_url_pattern")
	}
	if b := strings.TrimSpace(c.BaseURL); b != "" {
		if why := baseURLProblem(b); why != "" {
			return fmt.Errorf("base_url %s", why)
		}
	}
	covers, err := normalizeAlsoCovers(c.AlsoCovers)
	if err != nil {
		return err
	}
	c.AlsoCovers = covers
	if c.Grant == OAuthGrantJWTBearer && strings.TrimSpace(c.JWTIssuer) == "" {
		return fmt.Errorf("jwt_bearer draft needs jwt_issuer")
	}
	if c.Grant == OAuthGrantPassword && strings.TrimSpace(c.Username) == "" {
		return fmt.Errorf("password draft needs a username (the resource-owner username)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var existing SecureCredential
	moved := false
	if s.db.Get(secureAPITable, c.Name, &existing) {
		c.CreatedAt = existing.CreatedAt
		c.LastUsedAt = existing.LastUsedAt
		moved = credDestinationMoved(existing, c)
	} else {
		c.CreatedAt = time.Now()
	}
	s.db.Set(secureAPITable, c.Name, c)
	// Placeholder secret so loadSecret finds something; the admin replaces
	// it with the real client_secret / private key / refresh token. A draft
	// that repoints an existing credential drops its real secret too: the
	// admin re-enabling what reads as a draft must not send the old key to
	// an address somebody else wrote.
	var hasSecret string
	if moved || !s.db.Get(secureAPITable, secureCredSecretKey(c.Name), &hasSecret) || hasSecret == "" || hasSecret == "(pending)" {
		s.db.CryptSet(secureAPITable, secureCredSecretKey(c.Name), "(pending)")
	}
	invalidateOAuthClient(c.Name)
	return nil
}

// SaveAPIDraft is the non-oauth sibling of SaveOAuthDraft: it persists a plain
// key-style credential's CONFIG without a secret — the "Builder scaffolds,
// admin completes" path for bearer / header / query / basic_auth APIs (the
// OPNsense case). Stored DISABLED with a "(pending)" secret placeholder; the
// admin pastes the real value (api key / bearer token / "key:secret" basic
// pair) in Administrator > Integrations > API Credentials and enables it. Validates so a malformed draft is
// rejected up front.
func (s *SecureAPI) SaveAPIDraft(c SecureCredential) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized")
	}
	if !validCredName(c.Name) {
		return fmt.Errorf("name must be lowercase letters/digits/underscores only, with no \"__\"")
	}
	if err := s.metadataRefusal(c); err != nil {
		return err
	}
	if err := thisMachineRefusal(c); err != nil {
		return err
	}
	switch c.Type {
	case SecureCredBearer, SecureCredBasicAuth, SecureCredAWS:
	case SecureCredHeader, SecureCredQuery:
		if strings.TrimSpace(c.ParamName) == "" {
			return fmt.Errorf("type %q draft needs a param_name (the header or query-param name)", c.Type)
		}
	case SecureCredFields:
		// What a tool's login needs, for the person to fill in: at least one
		// secret field, or there is nothing for them to finish (settings
		// alone belong in the tool). A secret field's value is dropped. Its
		// configuration is checked as a save will check it, so a draft the
		// person cannot finish is refused now, not on their save.
		if err := s.checkConfig(&c, ""); err != nil {
			return err
		}
		secret := false
		for _, f := range c.Fields {
			secret = secret || f.Secret
		}
		if !secret {
			return fmt.Errorf("a fields draft declares at least one secret field, the value the person types: settings alone need no credential")
		}
	default:
		return fmt.Errorf("api draft type must be bearer, header, query, basic_auth, aws_sigv4 or fields (oauth2 uses the oauth draft)")
	}
	if c.Type == SecureCredAWS {
		if err := checkAWSCredential(c, ""); err != nil {
			return err
		}
	}
	if strings.TrimSpace(c.BaseURL) == "" && strings.TrimSpace(c.AllowedURLPattern) == "" {
		return fmt.Errorf("draft needs a base_url (e.g. https://192.168.0.1) or an allowed_url_pattern")
	}
	if b := strings.TrimSpace(c.BaseURL); b != "" {
		if why := baseURLProblem(b); why != "" {
			return fmt.Errorf("base_url %s", why)
		}
	}
	covers, err := normalizeAlsoCovers(c.AlsoCovers)
	if err != nil {
		return err
	}
	c.AlsoCovers = covers
	c.Disabled = true // inert until the secret is added + enabled
	s.mu.Lock()
	defer s.mu.Unlock()
	// Owner-aware key: a global (admin) draft keys by bare name; a user-owned
	// draft keys by the @u:<owner>:<name> tuple, so a personally-crafted API
	// credential lands in the user's OWN namespace ("API credentials") for
	// them to finish, rather than the admin pool.
	key := credStoreKey(c.Owner, c.Name)
	secretKey := secureCredSecretKey(key)
	var existing SecureCredential
	moved := false
	if s.db.Get(secureAPITable, key, &existing) {
		c.CreatedAt = existing.CreatedAt
		c.LastUsedAt = existing.LastUsedAt
		moved = credDestinationMoved(existing, c)
	} else {
		c.CreatedAt = time.Now()
	}
	s.db.Set(secureAPITable, key, c)
	// A draft that repoints the credential drops what people gave for the old
	// address, as an edit that moves it does.
	if moved {
		s.forgetPerPersonSecrets(key)
	}
	// Placeholder secret so the UI flags "needs secret"; the owner replaces it
	// with the real value. A repointing draft drops a real secret, as above.
	var hasSecret string
	if moved || !s.db.Get(secureAPITable, secretKey, &hasSecret) || hasSecret == "" || hasSecret == "(pending)" {
		s.db.CryptSet(secureAPITable, secretKey, "(pending)")
	}
	return nil
}

// OAuthDraftPending reports whether a credential is an unfinished oauth2
// draft (config present, real secret not yet supplied). The admin UI uses
// this to badge it "needs secret".
func (s *SecureAPI) OAuthDraftPending(name string) bool {
	if c, ok := s.Load(name); !ok || c.Type != SecureCredOAuth2 {
		return false
	}
	secret, ok := s.loadSecret(name)
	return !ok || secret == "" || secret == "(pending)"
}

// TestMintFromPosted mints (and discards) an access token from a credential
// config supplied directly (typically the admin form's current working
// state), without requiring a save first. The posted secret is used when
// present; when blank (the admin is editing an existing credential and left
// the secret field untouched) it falls back to the stored secret. This is
// what the admin UI's inline "Test token" button calls so the operator can
// verify the config + secret before or after committing it.
func (s *SecureAPI) TestMintFromPosted(ctx context.Context, c SecureCredential, postedSecret string) (string, error) {
	if !s.ready() {
		return "", fmt.Errorf("secure-api store not initialized")
	}
	if c.Type != SecureCredOAuth2 {
		return "", fmt.Errorf("only oauth2 credentials mint tokens")
	}
	if strings.TrimSpace(c.Grant) == "" || strings.TrimSpace(c.TokenURL) == "" {
		return "", fmt.Errorf("grant and token_url are required to test")
	}
	if !validCredName(c.Name) {
		return "", fmt.Errorf("name must be a credential's name: lowercase letters, digits and underscores, with no \"__\"")
	}
	// The password grant reads the STORED password by name inside the mint,
	// whatever the posted form holds: test a moved token host only once saved.
	if prev, ok := s.Load(c.Name); ok && c.Grant == OAuthGrantPassword && credDestinationMoved(prev, c) {
		return "", fmt.Errorf("the token URL differs from the saved one: save the credential (and re-enter its secrets) before testing it")
	}
	secret := strings.TrimSpace(postedSecret)
	if secret == "" || secret == "(pending)" {
		// The stored secret is used only for the credential it belongs to,
		// posted as it is stored: a name that is not a credential's (a
		// "@u:<user>:<name>" key, a "__" key) or a record pointed at another
		// token host would send somebody's secret to an address of the
		// poster's choosing.
		if prev, ok := s.Load(c.Name); ok && validCredName(c.Name) && prev.Type == c.Type && !credDestinationMoved(prev, c) {
			if stored, ok := s.loadSecret(c.Name); ok {
				secret = strings.TrimSpace(stored)
			}
		}
	}
	if secret == "" || secret == "(pending)" {
		return "", fmt.Errorf("enter the client secret / private key / refresh token to test")
	}
	// Don't let a test built from possibly-unsaved config poison the cached
	// client for the saved credential — invalidate on both sides of the mint.
	invalidateOAuthClient(c.Name)
	_, _, ttl, err := s.mintOAuthGrantCtx(ctx, c, secret)
	invalidateOAuthClient(c.Name)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("OK: minted an access token via %s (valid ~%s).", c.Grant, ttl.Round(time.Second)), nil
}

// TestMintToken mints (and discards) an access token for an oauth2
// credential and reports the outcome — the enabler for LLM-assisted setup:
// the model fills the config in from the API's OAuth docs, calls this to
// verify, and reads any error to iterate. Never returns the token itself.
func (s *SecureAPI) TestMintToken(ctx context.Context, name string) (string, error) {
	c, ok := s.Load(name)
	if !ok {
		return "", fmt.Errorf("credential %q not found", name)
	}
	if c.Type != SecureCredOAuth2 {
		return "", fmt.Errorf("credential %q is not an oauth2 credential", name)
	}
	secret, ok := s.loadSecret(name)
	if !ok || secret == "" {
		return "", fmt.Errorf("credential %q has no stored secret (the client_secret / private key / refresh token)", name)
	}
	invalidateOAuthClient(name)
	_, _, ttl, err := s.mintOAuthGrantCtx(ctx, c, secret)
	if err != nil {
		return "", err
	}
	scope := strings.TrimSpace(c.BaseURL)
	if scope == "" {
		scope = c.AllowedURLPattern
	}
	return fmt.Sprintf("OK: minted an access token via %s (valid ~%s). Ready to use as fetch_url_%s against %s.", c.Grant, ttl.Round(time.Second), c.Name, scope), nil
}
