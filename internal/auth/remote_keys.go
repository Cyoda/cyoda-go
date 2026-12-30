package auth

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/cyoda/cyoda-go-spi/strictjson"
)

// ErrKeysUnavailable is returned by RemoteKeySource when the server's keys
// could not be read, so that nothing can be said about the kid asked for.
// Callers match it with errors.Is.
var ErrKeysUnavailable = errors.New("verification keys unavailable")

const (
	// remoteKeysMaxAge bounds how long a key verifies after the server stopped
	// publishing it, also while the server cannot be reached.
	remoteKeysMaxAge = 5 * time.Minute
	// remoteKeysPause is the least time between two reads. Anyone can send an
	// unknown kid; it must not become load on the server.
	remoteKeysPause = time.Second
	// remoteKeysTimeout bounds one read, the body included.
	remoteKeysTimeout = 5 * time.Second
	// remoteKeysMaxBytes bounds the document. A key takes less than 1 KiB.
	remoteKeysMaxBytes = 1 << 20
)

// RemoteKeySource is a KeySource over the key document that a cyoda server
// publishes (JWKSHandler). It reads the document when it meets a kid it does
// not know and when its copy is remoteKeysMaxAge old. It is safe for concurrent
// use, and a key it knows is returned without waiting for a read under way.
type RemoteKeySource struct {
	url    string
	client *http.Client

	reading chan struct{} // holds one element during a read; taken before mu

	mu      sync.Mutex // guards the fields below; never held during a read
	keys    map[string]*rsa.PublicKey
	asOf    time.Time // when the read that returned keys began
	lastEnd time.Time // when the last read ended, failed or not
	lastErr error     // its outcome
}

// NewRemoteKeySource returns a KeySource for the document at jwksURL, read
// with client.
func NewRemoteKeySource(jwksURL string, client *http.Client) *RemoteKeySource {
	return &RemoteKeySource{url: jwksURL, client: client, reading: make(chan struct{}, 1)}
}

// GetKey returns the public key of kid. The error matches ErrKeyNotFound if
// the last read did not contain the key, and ErrKeysUnavailable if the last
// read failed. Within remoteKeysPause of a read the server is not asked again,
// so a key published since then is not found until the pause is over. The error
// never carries the kid.
func (s *RemoteKeySource) GetKey(kid string) (*rsa.PublicKey, error) {
	if key := s.known(kid); key != nil {
		return key, nil
	}
	if err := s.refresh(kid); err != nil {
		return nil, err
	}
	if key := s.known(kid); key != nil {
		return key, nil
	}
	return nil, ErrKeyNotFound
}

// known returns the key of kid from the copy, or nil if the copy does not hold
// it or is too old to be trusted.
func (s *RemoteKeySource) known(kid string) *rsa.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	if age(s.asOf) >= remoteKeysMaxAge {
		return nil
	}
	return s.keys[kid]
}

// refresh reads the document, unless the read of another caller has brought
// kid meanwhile or the last read is less than remoteKeysPause ago. It returns
// the outcome of the last read. Callers that arrive during a read wait for it
// and share its outcome.
func (s *RemoteKeySource) refresh(kid string) error {
	s.reading <- struct{}{}
	defer func() { <-s.reading }()
	if s.known(kid) != nil {
		return nil
	}
	if recent, err := s.lastRead(); recent {
		return err
	}

	began := time.Now() // realtime: auth key and token validity
	keys, err := s.read()
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastEnd, s.lastErr = time.Now(), err // realtime: throttling of key reads
	if err == nil {
		s.keys, s.asOf = keys, began
	}
	return err
}

// lastRead reports whether the last read ended less than remoteKeysPause ago,
// and its outcome.
func (s *RemoteKeySource) lastRead() (recent bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return age(s.lastEnd) < remoteKeysPause, s.lastErr
}

// age returns the time since t by the monotonic or the wall clock, whichever
// says more. The monotonic clock can stand still while the host or container is
// suspended, and the wall clock can be set back.
func age(t time.Time) time.Duration {
	now := time.Now() // realtime: age and throttling of key reads
	return max(now.Sub(t), now.Round(0).Sub(t.Round(0)))
}

// read fetches the document and returns its keys by kid.
func (s *RemoteKeySource) read() (map[string]*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(context.Background(), remoteKeysTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build key request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to read keys: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to read keys: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, remoteKeysMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read keys: %w", err)
	}
	if len(body) > remoteKeysMaxBytes {
		return nil, fmt.Errorf("failed to read keys: document exceeds %d bytes", remoteKeysMaxBytes)
	}
	return parseKeySet(body)
}

// parseKeySet returns the RS256 signature keys of a key document by kid. Any
// other entry is left out, so a token that names it is refused; signature keys
// and unreadable entries left out are counted in the log. A document without a
// keys member is not a key set and is an error, as is one that uses a kid
// twice; an empty set is not.
func parseKeySet(doc []byte) (map[string]*rsa.PublicKey, error) {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := strictjson.Decode(doc, &set, strictjson.AllowUnknownMembers); err != nil {
		return nil, fmt.Errorf("failed to parse keys: %w", err)
	}
	if set.Keys == nil {
		return nil, errors.New("failed to parse keys: document has no key set")
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	seen := make(map[string]bool, len(set.Keys))
	skipped := 0
	for _, raw := range set.Keys {
		var entry jwkEntry
		if err := strictjson.Decode(raw, &entry, strictjson.AllowUnknownMembers); err != nil {
			skipped++
			continue
		}
		if entry.KID != "" && seen[entry.KID] {
			return nil, errors.New("failed to parse keys: document uses a kid twice")
		}
		seen[entry.KID] = true
		if entry.Use != "sig" {
			continue
		}
		key, err := parseRSAPublicKeyFromJWK(raw)
		if err != nil || entry.Alg != "RS256" || entry.KID == "" {
			skipped++
			continue
		}
		keys[entry.KID] = key
	}
	if skipped > 0 {
		slog.Warn("skipped published signature keys that cannot be used", "pkg", "auth", "count", skipped)
	}
	return keys, nil
}
