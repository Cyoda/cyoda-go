package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	calloutIssuer   = "https://cyoda.example"
	calloutAudience = "https://node.example"
	calloutTenant   = "tenant-a"
)

func calloutRequest() CalloutTokenRequest {
	return CalloutTokenRequest{
		Issuer:   calloutIssuer,
		Audience: calloutAudience,
		Tenant:   calloutTenant,
		TTL:      30 * time.Second,
	}
}

func testRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

// signRaw signs any header and claims with RS256, whatever the header says.
func signRaw(t *testing.T, key *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	c, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	input := encodeSeg(h) + "." + encodeSeg(c)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return input + "." + encodeSeg(sig)
}

func TestCalloutToken_RoundTrip(t *testing.T) {
	ks := newTestKeyStore(t, testRSAKey(t))
	before := time.Now().Unix()
	tok, err := MintCalloutToken(context.Background(), ks, calloutRequest())
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	after := time.Now().Unix()

	if err := VerifyCalloutToken(tok, NewLocalKeySource(ks), calloutAudience, calloutTenant); err != nil {
		t.Errorf("verify: %v", err)
	}

	parsed, err := Parse(tok)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	current, err := ks.Current()
	if err != nil {
		t.Fatalf("current key: %v", err)
	}
	wantHeader := map[string]any{"alg": "RS256", "typ": "callout+jwt", "kid": current.KID}
	if !maps.Equal(parsed.Header, wantHeader) {
		t.Errorf("header = %v, want %v", parsed.Header, wantHeader)
	}

	names := slices.Sorted(maps.Keys(parsed.Claims))
	if want := []string{"aud", "exp", "iat", "iss", "jti", "tenant"}; !slices.Equal(names, want) {
		t.Fatalf("claims = %v, want %v", names, want)
	}
	for name, want := range map[string]any{
		"iss": calloutIssuer, "aud": calloutAudience, "tenant": calloutTenant,
	} {
		if parsed.Claims[name] != want {
			t.Errorf("%s = %v, want %v", name, parsed.Claims[name], want)
		}
	}
	iat, _ := parsed.Claims["iat"].(float64)
	exp, _ := parsed.Claims["exp"].(float64)
	if int64(iat) < before || int64(iat) > after {
		t.Errorf("iat = %v, want between %d and %d", iat, before, after)
	}
	if exp-iat != 30 {
		t.Errorf("exp - iat = %v s, want 30", exp-iat)
	}

	second, err := MintCalloutToken(context.Background(), ks, calloutRequest())
	if err != nil {
		t.Fatalf("second mint: %v", err)
	}
	parsedSecond, err := Parse(second)
	if err != nil {
		t.Fatalf("parse second: %v", err)
	}
	if jti, _ := parsed.Claims["jti"].(string); jti == "" || jti == parsedSecond.Claims["jti"] {
		t.Errorf("jti must be set and differ between tokens, got %q twice", jti)
	}
}

// TestCalloutToken_VerifiesAgainstPublishedKeys joins the two ends as they run:
// the token of one node, the key document it serves, and a remote reader.
func TestCalloutToken_VerifiesAgainstPublishedKeys(t *testing.T) {
	ks := newTestKeyStore(t, testRSAKey(t))
	srv := httptest.NewServer(NewJWKSHandler(ks, time.Second))
	defer srv.Close()
	tok, err := MintCalloutToken(context.Background(), ks, calloutRequest())
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	keys := NewRemoteKeySource(srv.URL, srv.Client())
	if err := VerifyCalloutToken(tok, keys, calloutAudience, calloutTenant); err != nil {
		t.Errorf("verify: %v", err)
	}
}

func TestVerifyCalloutToken_Refuses(t *testing.T) {
	key, otherKey := testRSAKey(t), testRSAKey(t)
	const kid = "kid-1"
	keys := staticKeySource{kid: &key.PublicKey}

	// Every value a row puts in place of a right one contains "forged", and no
	// error may repeat it.
	rows := []struct {
		name   string
		key    *rsa.PrivateKey
		mutate func(header, claims map[string]any)
		want   string
	}{
		{name: "wrong audience", mutate: func(_, c map[string]any) { c["aud"] = "https://forged.example" }, want: "aud"},
		{name: "audience as an array", mutate: func(_, c map[string]any) { c["aud"] = []any{calloutAudience} }, want: "aud"},
		{name: "no audience", mutate: func(_, c map[string]any) { delete(c, "aud") }, want: "aud"},
		{name: "wrong tenant", mutate: func(_, c map[string]any) { c["tenant"] = "forged-tenant" }, want: "tenant"},
		{name: "tenant as an array", mutate: func(_, c map[string]any) { c["tenant"] = []any{calloutTenant} }, want: "tenant"},
		{name: "no tenant", mutate: func(_, c map[string]any) { delete(c, "tenant") }, want: "tenant"},
		{name: "expired", mutate: func(_, c map[string]any) { c["iat"], c["exp"] = nowOffset(-600), nowOffset(-300) }, want: "expired"},
		{name: "no expiry", mutate: func(_, c map[string]any) { delete(c, "exp") }, want: "exp"},
		{name: "expiry as a string", mutate: func(_, c map[string]any) { c["exp"] = "9999999999" }, want: "exp"},
		{name: "no issue time", mutate: func(_, c map[string]any) { delete(c, "iat") }, want: "iat"},
		{name: "issue time as a string", mutate: func(_, c map[string]any) { c["iat"] = "1" }, want: "iat"},
		{name: "issued in the future", mutate: func(_, c map[string]any) { c["iat"], c["exp"] = nowOffset(300), nowOffset(600) }, want: "future"},
		{name: "typ JWT", mutate: func(h, _ map[string]any) { h["typ"] = "JWT" }, want: "typ"},
		{name: "another typ", mutate: func(h, _ map[string]any) { h["typ"] = "forged+jwt" }, want: "typ"},
		{name: "no typ", mutate: func(h, _ map[string]any) { delete(h, "typ") }, want: "typ"},
		{name: "alg none", mutate: func(h, _ map[string]any) { h["alg"] = "none" }, want: "alg"},
		{name: "another alg", mutate: func(h, _ map[string]any) { h["alg"] = "forged256" }, want: "alg"},
		{name: "another key", key: otherKey, mutate: func(_, _ map[string]any) {}, want: "signature"},
		{name: "unknown kid", mutate: func(h, _ map[string]any) { h["kid"] = "forged-kid" }, want: "kid not found"},
		{name: "no kid", mutate: func(h, _ map[string]any) { delete(h, "kid") }, want: "missing kid"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			header := map[string]any{"alg": "RS256", "typ": "callout+jwt", "kid": kid}
			claims := map[string]any{
				"iss": calloutIssuer, "aud": calloutAudience, "tenant": calloutTenant,
				"iat": nowOffset(0), "exp": nowOffset(30), "jti": "id-1",
			}
			if err := VerifyCalloutToken(signRaw(t, key, header, claims), keys, calloutAudience, calloutTenant); err != nil {
				t.Fatalf("the token must pass before the change under test: %v", err)
			}
			row.mutate(header, claims)
			signingKey := key
			if row.key != nil {
				signingKey = row.key
			}
			requireRefusal(t, signRaw(t, signingKey, header, claims), keys, row.want)
		})
	}

	t.Run("alg none without a signature", func(t *testing.T) {
		tok := signRaw(t, key,
			map[string]any{"alg": "none", "typ": "callout+jwt", "kid": kid},
			map[string]any{"aud": calloutAudience, "tenant": calloutTenant, "iat": nowOffset(0), "exp": nowOffset(30)})
		requireRefusal(t, tok[:strings.LastIndex(tok, ".")+1], keys, "alg")
	})
	t.Run("an ordinary client token", func(t *testing.T) {
		requireRefusal(t, signTokenWithKey(t, kid, key, calloutIssuer, "client-1", calloutTenant, 300), keys, "typ")
	})
	t.Run("not a token", func(t *testing.T) {
		// The JSON decoder names the character it stops at.
		requireRefusal(t, encodeSeg([]byte("Zforged"))+".e30.e30", keys, "malformed")
	})
}

func requireRefusal(t *testing.T, tok string, keys KeySource, want string) {
	t.Helper()
	err := VerifyCalloutToken(tok, keys, calloutAudience, calloutTenant)
	if err == nil {
		t.Fatal("the token was accepted")
	}
	if errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("error = %v: a refusal must not read as an outage", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to name %q", err, want)
	}
	if strings.Contains(err.Error(), "forged") || strings.Contains(err.Error(), "'Z'") {
		t.Errorf("error repeats part of the token: %q", err)
	}
}

func TestVerifyCalloutToken_KeysUnavailable(t *testing.T) {
	ks := newTestKeyStore(t, testRSAKey(t))
	tok, err := MintCalloutToken(context.Background(), ks, calloutRequest())
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	err = VerifyCalloutToken(tok, NewRemoteKeySource(srv.URL, srv.Client()), calloutAudience, calloutTenant)
	if !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("error = %v, want ErrKeysUnavailable", err)
	}
}

// TestJWKSValidator_RefusesCalloutToken: a callout token opens no API door,
// though the same issuer and key signed it.
func TestJWKSValidator_RefusesCalloutToken(t *testing.T) {
	ks := newTestKeyStore(t, testRSAKey(t))
	tok, err := MintCalloutToken(context.Background(), ks, calloutRequest())
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	for name, audience := range map[string]string{
		"no expected audience":          "",
		"expected audience is the same": calloutAudience,
	} {
		t.Run(name, func(t *testing.T) {
			v := NewValidatorFromSource(NewLocalKeySource(ks), calloutIssuer)
			v.SetExpectedAudience(audience)
			uc, _, err := v.Validate(tok)
			if err == nil {
				t.Fatalf("the token was accepted as %+v", uc)
			}
			// The last check to fail: signature, issuer, time and audience are right.
			if !strings.Contains(err.Error(), "missing user identity") {
				t.Errorf("error = %q, want the refusal for a token that names no user", err)
			}
		})
	}
}
