package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"time"
)

// Sign creates a signed RS256 JWT with signer.
func Sign(ctx context.Context, claims map[string]any, signer Signer, kid string) (string, error) {
	return sign(ctx, "JWT", claims, signer, kid)
}

// sign is Sign with the header's typ as a parameter.
func sign(ctx context.Context, typ string, claims map[string]any, signer Signer, kid string) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": typ, "kid": kid}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("failed to marshal header: %w", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("failed to marshal claims: %w", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	hash := sha256.Sum256([]byte(signingInput))
	sig, err := signer.Sign(ctx, hash[:])
	if err != nil {
		return "", fmt.Errorf("failed to sign token: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ParsedToken holds a parsed but not yet verified JWT.
type ParsedToken struct {
	Header       map[string]any
	Claims       map[string]any
	Signature    []byte
	SigningInput string
}

// Parse splits and decodes a JWT without verifying. No error carries a part of
// the token; the JSON decoder's own error would, so it is left out.
func Parse(tokenString string) (*ParsedToken, error) {
	parts := strings.SplitN(tokenString, ".", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid token: expected 3 parts, got %d", len(parts))
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("invalid header encoding: %w", err)
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("invalid claims encoding: %w", err)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("invalid signature encoding: %w", err)
	}

	var header map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, fmt.Errorf("invalid header JSON")
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return nil, fmt.Errorf("invalid claims JSON")
	}

	return &ParsedToken{
		Header:       header,
		Claims:       claims,
		Signature:    sigBytes,
		SigningInput: parts[0] + "." + parts[1],
	}, nil
}

// Verify checks the RS256 signature. ALWAYS uses SHA256 regardless of alg header.
func Verify(signingInput string, signature []byte, publicKey *rsa.PublicKey) error {
	hash := sha256.Sum256([]byte(signingInput))
	return rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, hash[:], signature)
}

// EnsureAlgRS256 rejects tokens whose header does not explicitly declare
// alg=RS256. This blocks two classic JWT attacks:
//
//   - alg:"none" — a token with an empty signature; naive validators that
//     trust the header and skip verification accept it.
//   - alg:"HS256" — algorithm confusion; an attacker signs with HMAC using
//     the RSA public key as the shared secret, and a validator that
//     switches on alg hands the public key to the HMAC verifier.
//
// Our signature path always computes SHA256/RS256 regardless of header,
// so the attacks do not succeed today; this guard fails fast with a clear
// message and prevents future refactors from accidentally introducing
// alg-driven dispatch.
//
// The error does not repeat the alg: it is attacker-chosen and reaches the log.
func EnsureAlgRS256(header map[string]any) error {
	alg, ok := header["alg"].(string)
	if !ok {
		return fmt.Errorf("missing alg in token header")
	}
	if alg != "RS256" {
		return fmt.Errorf("unsupported alg: only RS256 is accepted")
	}
	return nil
}

// ValidateClaims checks the exp and iat claims, which must be present, and nbf
// if present.
func ValidateClaims(claims map[string]any, clockSkew time.Duration) error {
	now := time.Now() // realtime: auth key and token validity
	exp, err := timeClaim(claims, "exp")
	if err != nil {
		return err
	}
	if now.After(exp.Add(clockSkew)) {
		return fmt.Errorf("token expired")
	}
	iat, err := timeClaim(claims, "iat")
	if err != nil {
		return err
	}
	if iat.After(now.Add(clockSkew)) {
		return fmt.Errorf("iat is in the future")
	}
	if _, present := claims["nbf"]; present {
		nbf, err := timeClaim(claims, "nbf")
		if err != nil {
			return err
		}
		if now.Before(nbf.Add(-clockSkew)) {
			return fmt.Errorf("token not yet valid (nbf)")
		}
	}
	return nil
}

// maxTimeClaim is the last second of the year 9999. A larger number is no
// date, and one beyond int64 would convert to some other time.
const maxTimeClaim = 253402300799

// timeClaim returns a claim that holds seconds since the Unix epoch.
func timeClaim(claims map[string]any, name string) (time.Time, error) {
	raw, present := claims[name]
	if !present {
		return time.Time{}, fmt.Errorf("missing %s claim", name)
	}
	seconds, ok := raw.(float64)
	if !ok || seconds < 0 || seconds > maxTimeClaim {
		return time.Time{}, fmt.Errorf("%s claim is not a time", name)
	}
	return time.Unix(int64(seconds), 0), nil
}

// decodeBase64URL decodes a base64url string, tolerating trailing '=' padding.
func decodeBase64URL(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	return base64.RawURLEncoding.DecodeString(s)
}

// ParseRSAPrivateKeyFromPEM parses a PEM-encoded RSA private key.
func ParseRSAPrivateKeyFromPEM(pemData []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, fmt.Errorf("no PEM block found")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// Try PKCS1 format
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("not an RSA private key")
	}
	return rsaKey, nil
}
