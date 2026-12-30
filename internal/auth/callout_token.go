package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	spi "github.com/cyoda/cyoda-go-spi"
)

// calloutTokenType is the typ header of a callout token. It keeps every other
// token that the same keys sign from passing as one.
const calloutTokenType = "callout+jwt"

// calloutClockSkew is how far the clocks of a node and a compute node may be
// apart.
const calloutClockSkew = 30 * time.Second

// CalloutTokenRequest says what a callout token claims.
type CalloutTokenRequest struct {
	Issuer   string
	Audience string // the URL of the endpoint called
	Tenant   spi.TenantID
	TTL      time.Duration
}

// MintCalloutToken returns the token by which this node proves who it is to a
// compute node it calls, signed with the current signing key. It names no user
// and carries no caas_org_id, so JWKSValidator refuses it.
func MintCalloutToken(ctx context.Context, keys KeyStore, req CalloutTokenRequest) (string, error) {
	kp, signer, err := keys.Signer()
	if err != nil {
		return "", fmt.Errorf("failed to select a signing key: %w", err)
	}
	now := time.Now() // realtime: auth key and token validity
	claims := map[string]any{
		"iss":    req.Issuer,
		"aud":    req.Audience,
		"tenant": string(req.Tenant),
		"iat":    now.Unix(),
		"exp":    now.Add(req.TTL).Unix(),
		"jti":    uuid.NewString(),
	}
	return sign(ctx, calloutTokenType, claims, signer, kp.KID)
}

// VerifyCalloutToken checks that tok is a callout token signed by a key of
// keys, valid now, and meant for audience and tenant. An error that matches
// ErrKeysUnavailable says that the keys could not be read, so the token was
// not judged; any other error refuses the token. No error carries a part of
// the token: it is the caller's own text until it is verified, and errors
// reach the log.
func VerifyCalloutToken(tok string, keys KeySource, audience string, tenant spi.TenantID) error {
	parsed, err := Parse(tok)
	if err != nil {
		// The decoder's error quotes the character it stops at.
		return errors.New("malformed callout token")
	}
	if typ, _ := parsed.Header["typ"].(string); typ != calloutTokenType {
		return fmt.Errorf("callout token refused: typ is not %s", calloutTokenType)
	}
	if err := EnsureAlgRS256(parsed.Header); err != nil {
		return fmt.Errorf("callout token refused: %w", err)
	}
	kid, _ := parsed.Header["kid"].(string)
	if kid == "" {
		return errors.New("callout token refused: missing kid in token header")
	}
	key, err := keys.GetKey(kid)
	if errors.Is(err, ErrKeysUnavailable) {
		return fmt.Errorf("failed to verify callout token: %w", err)
	}
	if err != nil {
		// A key source's own error may name the kid.
		return fmt.Errorf("callout token refused: %w", ErrKeyNotFound)
	}
	if err := Verify(parsed.SigningInput, parsed.Signature, key); err != nil {
		return fmt.Errorf("callout token refused: %w", ErrSignatureFailure)
	}
	if err := ValidateClaims(parsed.Claims, calloutClockSkew); err != nil {
		return fmt.Errorf("callout token refused: %w", err)
	}
	// One endpoint is the audience, so aud is a string, never an array.
	if aud, ok := parsed.Claims["aud"].(string); !ok || aud != audience {
		return errors.New("callout token refused: aud is not this endpoint")
	}
	if claimed, ok := parsed.Claims["tenant"].(string); !ok || claimed != string(tenant) {
		return errors.New("callout token refused: tenant is not the expected one")
	}
	return nil
}
