package endpoint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/common"
)

const (
	googleMetadataServer = "http://metadata.google.internal"
	// googleTokenMargin is how long before its expiry an ID token is replaced.
	googleTokenMargin = 5 * time.Minute
	googleTokenMax    = 64 << 10
)

// googleLogin gets Google-signed ID tokens of this machine's service account
// from the metadata server.
type googleLogin struct {
	server string
	client *http.Client

	mu     sync.Mutex
	tokens map[string]googleToken // by audience
}

type googleToken struct {
	text   string
	asked  time.Time     // when the request for it began
	usable time.Duration // how long after that it is used
}

func newGoogleLogin(server string) *googleLogin {
	return &googleLogin{
		server: server,
		tokens: map[string]googleToken{},
		client: &http.Client{
			// No proxy can reach the server, and it is asked too rarely for a
			// connection to be kept.
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// token returns an ID token for audience.
func (g *googleLogin) token(ctx context.Context, audience string) (string, error) {
	cached := func() googleToken {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.tokens[audience]
	}()
	if common.Elapsed(cached.asked) < cached.usable {
		return cached.text, nil
	}
	fresh, err := g.fetch(ctx, audience)
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tokens[audience] = fresh
	return fresh.text, nil
}

func (g *googleLogin) fetch(ctx context.Context, audience string) (googleToken, error) {
	asked := time.Now() // realtime: auth validity
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		g.server+"/computeMetadata/v1/instance/service-accounts/default/identity?audience="+url.QueryEscape(audience), nil)
	if err != nil {
		return googleToken{}, fmt.Errorf("failed to build the request: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := g.client.Do(req)
	if err != nil {
		return googleToken{}, fmt.Errorf("failed to ask the metadata server: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return googleToken{}, fmt.Errorf("the metadata server answered with HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, googleTokenMax))
	if err != nil {
		return googleToken{}, fmt.Errorf("failed to read the metadata server's answer: %w", err)
	}
	text := strings.TrimSpace(string(body))
	// The endpoint's platform checks the signature; only the expiry is read here.
	parsed, err := auth.Parse(text)
	if err != nil {
		return googleToken{}, errors.New("the metadata server's answer is not a token")
	}
	exp, ok := parsed.Claims["exp"].(float64)
	if !ok {
		return googleToken{}, errors.New("the metadata server's answer is not a token that expires")
	}
	life := time.Unix(int64(exp), 0).Sub(asked)
	return googleToken{text: text, asked: asked, usable: life - googleTokenMargin}, nil
}
