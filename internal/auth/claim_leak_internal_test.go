package auth

import (
	"strings"
	"testing"
)

// TestJWKSValidator_ErrorsCarryNoTokenValue: a refusal reaches the log and the
// token is the caller's own text, so no error repeats what it says.
func TestJWKSValidator_ErrorsCarryNoTokenValue(t *testing.T) {
	key := testRSAKey(t)
	ks := newTestKeyStore(t, key)
	current, err := ks.Current()
	if err != nil {
		t.Fatalf("current key: %v", err)
	}
	for name, mutate := range map[string]func(header, claims map[string]any){
		"alg":              func(h, _ map[string]any) { h["alg"] = "forged" },
		"kid":              func(h, _ map[string]any) { h["kid"] = "forged" },
		"iss":              func(_, c map[string]any) { c["iss"] = "forged" },
		"aud":              func(_, c map[string]any) { c["aud"] = "forged" },
		"aud as an array":  func(_, c map[string]any) { c["aud"] = []any{"forged"} },
		"aud as an object": func(_, c map[string]any) { c["aud"] = map[string]any{"forged": "forged"} },
	} {
		t.Run(name, func(t *testing.T) {
			v := NewValidatorFromSource(NewLocalKeySource(ks), calloutIssuer)
			v.SetExpectedAudience(calloutAudience)
			header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": current.KID}
			claims := map[string]any{
				"iss": calloutIssuer, "aud": calloutAudience, "sub": "u1", "caas_org_id": "org-1",
				"iat": nowOffset(0), "exp": nowOffset(60),
			}
			if _, _, err := v.Validate(signRaw(t, key, header, claims)); err != nil {
				t.Fatalf("the token must pass before the change under test: %v", err)
			}
			mutate(header, claims)
			_, _, err := v.Validate(signRaw(t, key, header, claims))
			if err == nil {
				t.Fatal("the token was accepted")
			}
			if strings.Contains(err.Error(), "forged") {
				t.Errorf("error repeats the token: %q", err)
			}
		})
	}
}

// TestParse_ErrorsCarryNoTokenValue: the JSON decoder quotes the character it
// stops at and a number it cannot hold.
func TestParse_ErrorsCarryNoTokenValue(t *testing.T) {
	const object = `{}`
	for name, tc := range map[string]struct{ header, claims, leak string }{
		"header character": {`Z`, object, "'Z'"},
		"claims character": {object, `Z`, "'Z'"},
		"claims number":    {object, `{"iat":4e999}`, "4e999"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(encodeSeg([]byte(tc.header)) + "." + encodeSeg([]byte(tc.claims)) + ".")
			if err == nil {
				t.Fatal("the token was parsed")
			}
			if strings.Contains(err.Error(), tc.leak) {
				t.Errorf("error repeats the token: %q", err)
			}
		})
	}
}
