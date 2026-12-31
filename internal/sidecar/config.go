package sidecar

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	"github.com/cyoda/cyoda-go/internal/common"
)

// The caller checks a sidecar can make.
const (
	// CallerCheckToken takes callouts only from a caller with a callout token
	// of the cyoda at CyodaURL.
	CallerCheckToken = "token"
	// CallerCheckNone takes callouts from every caller. A cyoda node in mock IAM
	// mode sends no callout token. A callback goes to whoever sent the callout it
	// belongs to, with everything in it, access tokens included. So this check
	// goes without a client, whose token the sidecar would add.
	CallerCheckNone = "none"
)

// The settings, each of which an error about it names.
const (
	envAppURL       = "CYODA_SIDECAR_APP_URL"
	envCyodaURL     = "CYODA_SIDECAR_CYODA_URL"
	envCyodaGRPCURL = "CYODA_SIDECAR_CYODA_GRPC_URL"
	envAudience     = "CYODA_SIDECAR_AUDIENCE"
	envTenantID     = "CYODA_SIDECAR_TENANT_ID"
	envClientID     = "CYODA_SIDECAR_CLIENT_ID"
	envClientSecret = "CYODA_SIDECAR_CLIENT_SECRET"
	envBindAddress  = "CYODA_SIDECAR_BIND_ADDRESS"
	envPort         = "CYODA_SIDECAR_PORT"
	envCallbackPort = "CYODA_SIDECAR_CALLBACK_PORT"
	envCallerCheck  = "CYODA_SIDECAR_CALLER_CHECK"
)

// Config is the configuration of a sidecar.
type Config struct {
	// AppURL is where callouts are posted, path included.
	AppURL string
	// CyodaURL is cyoda's public address with its context path.
	CyodaURL string
	// CyodaGRPCURL is cyoda's public address for gRPC, without a path. If it is
	// empty, the scheme and host of CyodaURL are.
	CyodaGRPCURL string
	// Audience is this compute node's URL as in the operator's list. Only
	// CallerCheckToken needs it.
	Audience string
	// TenantID is the tenant of the client and, with CallerCheckToken, the only
	// one whose callouts are taken.
	TenantID spi.TenantID
	// ClientID and ClientSecret are those of an M2M client, or both empty.
	// CallerCheckNone needs them empty.
	ClientID, ClientSecret string
	// CallerCheck is CallerCheckToken or CallerCheckNone.
	CallerCheck string
	// BindAddress is the host on which Listen opens the port for callouts, an
	// IPv6 address without brackets. Listen refuses an empty one, which would
	// mean every address.
	BindAddress string
	// Port and CallbackPort are the ports that Listen opens. For 0 the system
	// chooses one.
	Port, CallbackPort int
}

// ConfigFromEnv reads the configuration from the environment and refuses one
// that New refuses. An empty variable counts as one that is not set. No error
// repeats the value of a setting that may hold a secret.
func ConfigFromEnv() (Config, error) {
	secret, err := common.ResolveSecretEnv(envClientSecret)
	if err != nil {
		return Config{}, fmt.Errorf("failed to read the client's secret: %w", err)
	}
	cfg := Config{
		AppURL:       os.Getenv(envAppURL),
		CyodaURL:     os.Getenv(envCyodaURL),
		CyodaGRPCURL: os.Getenv(envCyodaGRPCURL),
		Audience:     os.Getenv(envAudience),
		TenantID:     spi.TenantID(os.Getenv(envTenantID)),
		ClientID:     os.Getenv(envClientID),
		ClientSecret: secret,
		CallerCheck:  envOr(envCallerCheck, CallerCheckToken),
		BindAddress:  envOr(envBindAddress, "127.0.0.1"),
	}
	if cfg.Port, err = portFromEnv(envPort, "8090"); err != nil {
		return Config{}, err
	}
	if cfg.CallbackPort, err = portFromEnv(envCallbackPort, "8091"); err != nil {
		return Config{}, err
	}
	if _, err := cfg.parse(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func portFromEnv(name, fallback string) (int, error) {
	port, err := strconv.ParseUint(envOr(name, fallback), 10, 16)
	if err != nil {
		return 0, fmt.Errorf("%s: not a port number from 0 to 65535", name)
	}
	return int(port), nil
}

// addresses are the parsed URLs of a Config.
type addresses struct {
	app         *Application
	cyoda, grpc *url.URL
	// audience is nil without the caller check that needs it.
	audience *url.URL
}

// parse checks c and parses its URLs.
func (c Config) parse() (addresses, error) {
	fail := func(setting string, err error) (addresses, error) {
		return addresses{}, fmt.Errorf("%s: %w", setting, err)
	}
	for _, s := range []struct{ name, value string }{
		{envAppURL, c.AppURL}, {envCyodaURL, c.CyodaURL}, {envTenantID, string(c.TenantID)},
	} {
		if s.value == "" {
			return fail(s.name, errors.New("required, but not set"))
		}
	}

	var a addresses
	var err error
	if a.app, err = NewApplication(c.AppURL); err != nil {
		return fail(envAppURL, err)
	}
	if a.cyoda, err = parsePublicURL(c.CyodaURL); err != nil {
		return fail(envCyodaURL, err)
	}
	a.grpc = &url.URL{Scheme: a.cyoda.Scheme, Host: a.cyoda.Host}
	if c.CyodaGRPCURL != "" {
		if a.grpc, err = parsePublicURL(c.CyodaGRPCURL); err != nil {
			return fail(envCyodaGRPCURL, err)
		}
		if a.grpc.Path != "" {
			return fail(envCyodaGRPCURL, errors.New("the URL must not have a path"))
		}
	}
	if err := common.ValidateAPITenantID(c.TenantID); err != nil {
		return fail(envTenantID, err)
	}

	switch c.CallerCheck {
	case CallerCheckNone:
		if c.ClientID != "" || c.ClientSecret != "" {
			return fail(envCallerCheck, fmt.Errorf("%s goes without %s and %s: every caller would get the client's token with the application's callbacks",
				CallerCheckNone, envClientID, envClientSecret))
		}
	case CallerCheckToken:
		if c.Audience == "" {
			return fail(envAudience, fmt.Errorf("required, but not set, when %s is %s", envCallerCheck, CallerCheckToken))
		}
		// The token names the URL as it is in the operator's list, which has
		// passed the same check.
		if a.audience, err = endpoint.ParseURL(c.Audience); err != nil {
			return fail(envAudience, err)
		}
	default:
		return fail(envCallerCheck, fmt.Errorf("must be %s or %s", CallerCheckToken, CallerCheckNone))
	}

	if (c.ClientID == "") != (c.ClientSecret == "") {
		return addresses{}, fmt.Errorf("%s and %s: set both or neither", envClientID, envClientSecret)
	}
	if c.Port == c.CallbackPort && c.Port != 0 {
		return addresses{}, fmt.Errorf("%s and %s must differ", envPort, envCallbackPort)
	}
	return a, nil
}

// parsePublicURL parses an address of cyoda, to which paths are added.
func parsePublicURL(s string) (*url.URL, error) {
	u, err := parseServerURL(s)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(s, "?#") {
		return nil, errors.New("the URL must not have a query or a fragment")
	}
	return u, nil
}
