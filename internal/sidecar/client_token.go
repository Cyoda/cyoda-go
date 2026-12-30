package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cyoda/cyoda-go/internal/common"
)

const (
	// tokenTimeout bounds one request for a token.
	tokenTimeout = 15 * time.Second
	// tokenUse is the share of a token's life for which it is used, so that
	// none expires on its way.
	tokenUse = 0.8
)

// errTokenRefused marks a failure to get a token that is not expected to pass:
// cyoda answered, and not with a token or a sign that it is overloaded.
var errTokenRefused = errors.New("cyoda gave no token")

// ClientToken gets bearer tokens for an M2M client with the client credentials
// grant and keeps the current one. No error of it carries a token, the client's
// secret or text that cyoda sent.
type ClientToken struct {
	endpoint   *url.URL
	id, secret string
	transport  http.RoundTripper

	mu      sync.Mutex
	token   string
	asked   time.Time     // when the request for token began
	usable  time.Duration // how long after that token is used
	running *tokenRequest // nil while none is
}

// tokenRequest is a request for a token. Its result is set before done closes.
type tokenRequest struct {
	done  chan struct{}
	token string
	err   error
}

// NewClientToken returns the source of tokens for the client id of tenant, a
// valid tenant id. cyoda is the public address of cyoda with its context path.
func NewClientToken(cyoda *url.URL, tenant, id, secret string) *ClientToken {
	return &ClientToken{
		endpoint:  cyoda.JoinPath("tenants", tenant, "oauth", "token"),
		id:        id,
		secret:    secret,
		transport: newRESTConns(),
	}
}

// Bearer returns a token that is not about to expire. Callers that need a new
// one at the same time wait for the same request, which goes on when one of
// them leaves. A failure is given to those who waited, and is not kept.
func (c *ClientToken) Bearer(ctx context.Context) (string, error) {
	token, request := c.current()
	if request == nil {
		return token, nil
	}
	select {
	case <-request.done:
		return request.token, request.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Forget makes Bearer get a new token if token is the current one. Of many
// callers whose requests were refused with the same token, only the first ends
// its use, and a late one does not end that of the token which replaced it.
func (c *ClientToken) Forget(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if token == c.token {
		c.token, c.usable = "", 0
	}
}

// current returns the token, or the request that gets the next one.
func (c *ClientToken) current() (string, *tokenRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if common.Elapsed(c.asked) < c.usable {
		return c.token, nil
	}
	if c.running == nil {
		c.running = &tokenRequest{done: make(chan struct{})}
		go c.renew(c.running)
	}
	return "", c.running
}

// renew carries out request.
func (c *ClientToken) renew(request *tokenRequest) {
	asked := time.Now() // realtime: token validity
	token, life, err := c.fetch()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.token, c.asked = token, asked
		c.usable = time.Duration(float64(life) * tokenUse)
	}
	c.running = nil
	request.token, request.err = token, err
	close(request.done)
}

// fetch asks cyoda for a token and returns it with its life. It follows no
// redirect, which would take the secret elsewhere.
func (c *ClientToken) fetch() (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tokenTimeout)
	defer cancel()
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("failed to build the token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// RFC 6749 2.3.1: each part is form-encoded within the header.
	req.SetBasicAuth(url.QueryEscape(c.id), url.QueryEscape(c.secret))
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		return "", 0, fmt.Errorf("failed to ask for a token: %w", withoutPeerText(err))
	}
	defer resp.Body.Close()
	if s := resp.StatusCode; s != http.StatusOK {
		if s >= 500 || s == http.StatusTooManyRequests || s == http.StatusRequestTimeout {
			return "", 0, fmt.Errorf("the token endpoint answered %d", s)
		}
		return "", 0, fmt.Errorf("%w: the token endpoint answered %d", errTokenRefused, s)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("failed to read the token: %w", withoutPeerText(err))
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal(raw, &answer) != nil || answer.AccessToken == "" || answer.ExpiresIn <= 0 {
		return "", 0, fmt.Errorf("%w: the token endpoint's answer has no access_token with a positive expires_in", errTokenRefused)
	}
	return answer.AccessToken, time.Duration(answer.ExpiresIn) * time.Second, nil
}
