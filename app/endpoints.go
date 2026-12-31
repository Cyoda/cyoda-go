package app

import (
	"context"
	"log/slog"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// loadEndpoints reads the operator's list of compute-node endpoints. An empty
// path is a server without endpoints.
func loadEndpoints(path string) ([]*internalgrpc.Endpoint, error) {
	if path == "" {
		return nil, nil
	}
	entries, err := endpoint.Load(path)
	if err != nil {
		return nil, err
	}
	endpoints := make([]*internalgrpc.Endpoint, 0, len(entries))
	for _, e := range entries {
		endpoints = append(endpoints, &internalgrpc.Endpoint{
			Name: e.Name, TenantID: e.Tenant, Tags: e.Tags, URL: e.URL, Login: e.Login,
		})
	}
	slog.Info("compute-node endpoints configured", "pkg", "app", "endpoints", len(endpoints))
	return endpoints, nil
}

// newEndpointClient returns the client for the endpoints, whose callbacks door
// serves. authSvc is nil in mock IAM mode: there is no signing key, so the
// client sends no callout token.
func newEndpointClient(cfg Config, authSvc *auth.AuthService, door *internalgrpc.CallbackDoor) *endpoint.Client {
	options := endpoint.Options{Callbacks: door.Serve}
	if authSvc != nil {
		options.Token = func(ctx context.Context, aud string, tenant spi.TenantID) (string, error) {
			return auth.MintCalloutToken(ctx, authSvc.KeyStore(), auth.CalloutTokenRequest{
				Issuer:   authSvc.Issuer(),
				Audience: aud,
				Tenant:   tenant,
				// A compute node reads the token when the stream opens, which is
				// within the ready budget.
				TTL: cfg.Callout.ReadyTimeout + cfg.Callout.PassAllowance,
			})
		}
	}
	return endpoint.NewClient(options)
}
