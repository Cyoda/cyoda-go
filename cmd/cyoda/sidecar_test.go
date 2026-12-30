//go:build !windows

package main

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/cmd/cyoda/help"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// TestSidecarConfigVars_MatchDefaults binds the defaults in 'cyoda help config
// all' to those of a sidecar that has only its required settings.
func TestSidecarConfigVars_MatchDefaults(t *testing.T) {
	listed := map[string]string{}
	for _, v := range help.RootConfigVars() {
		if v.Topic == "sidecar" {
			listed[v.Name] = v.Default
			t.Setenv(v.Name, "")
		}
	}
	t.Setenv("CYODA_SIDECAR_CLIENT_SECRET_FILE", "")
	t.Setenv("CYODA_SIDECAR_APP_URL", "http://127.0.0.1:8080")
	t.Setenv("CYODA_SIDECAR_CYODA_URL", "https://cyoda.example/api")
	t.Setenv("CYODA_SIDECAR_AUDIENCE", "https://node.example")
	t.Setenv("CYODA_SIDECAR_TENANT_ID", "acme")
	cfg, err := sidecar.ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	want := map[string]string{
		"CYODA_SIDECAR_APP_URL":        "",
		"CYODA_SIDECAR_CYODA_URL":      "",
		"CYODA_SIDECAR_CYODA_GRPC_URL": cfg.CyodaGRPCURL,
		"CYODA_SIDECAR_AUDIENCE":       "",
		"CYODA_SIDECAR_TENANT_ID":      "",
		"CYODA_SIDECAR_CLIENT_ID":      cfg.ClientID,
		"CYODA_SIDECAR_CLIENT_SECRET":  cfg.ClientSecret,
		"CYODA_SIDECAR_BIND_ADDRESS":   cfg.BindAddress,
		"CYODA_SIDECAR_PORT":           strconv.Itoa(cfg.Port),
		"CYODA_SIDECAR_CALLBACK_PORT":  strconv.Itoa(cfg.CallbackPort),
		"CYODA_SIDECAR_CALLER_CHECK":   cfg.CallerCheck,
	}
	if !maps.Equal(listed, want) {
		t.Errorf("listed defaults = %v\nwant %v", listed, want)
	}
}

// startSidecar starts 'cyoda sidecar' for the application at appURL.
func startSidecar(t *testing.T, appURL string, env ...string) *cyodaChild {
	t.Helper()
	return startCyodaWithArgs(t, []string{"sidecar"}, append([]string{
		"CYODA_SIDECAR_APP_URL=" + appURL,
		"CYODA_SIDECAR_CYODA_URL=http://127.0.0.1:1/api",
		"CYODA_SIDECAR_TENANT_ID=acme",
		"CYODA_SIDECAR_CALLER_CHECK=none",
		"CYODA_SIDECAR_PORT=0",
		"CYODA_SIDECAR_CALLBACK_PORT=0",
	}, env...)...)
}

// openCallout gives the sidecar c a callout and returns its stream.
func openCallout(t *testing.T, c *cyodaChild) cyodapb.CalloutService_CalloutClient {
	t.Helper()
	started := regexp.MustCompile(`msg="sidecar starting".* callouts=(\S+)`)
	var addr string
	for deadline := time.Now().Add(15 * time.Second); addr == ""; time.Sleep(50 * time.Millisecond) {
		if m := started.FindStringSubmatch(c.out.String()); m != nil {
			addr = m[1]
		} else if time.Now().After(deadline) {
			t.Fatal("the sidecar did not log its address within 15s")
		}
	}
	cc, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	s, err := cyodapb.NewCalloutServiceClient(cc).Callout(ctx)
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	if f, err := s.Recv(); err != nil || f.GetReady() == nil {
		t.Fatalf("first frame = %v, %v; want ready", f, err)
	}
	if err := s.Send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Work{Work: &cepb.CloudEvent{
		Id: "e-1", Source: "cyoda", SpecVersion: "1.0", Type: internalgrpc.EntityProcessorCalculationRequest,
		Data: &cepb.CloudEvent_TextData{TextData: `{}`},
	}}}); err != nil {
		t.Fatalf("send: %v", err)
	}
	return s
}

// TestSidecar_OnSIGTERM_FinishesTheOpenCallout: a SIGTERM lets the callout that
// is open reach its answer, and the process then exits 0.
func TestSidecar_OnSIGTERM_FinishesTheOpenCallout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in -short mode")
	}
	called, proceed := make(chan struct{}, 1), make(chan struct{})
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		called <- struct{}{}
		select {
		case <-proceed:
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer app.Close()
	child := startSidecar(t, app.URL)
	s := openCallout(t, child)
	select {
	case <-called:
	case <-time.After(15 * time.Second):
		t.Fatal("the application was not called")
	}

	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(child.out.String(), "sidecar stopping"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sidecar did not take the signal")
		}
	}
	close(proceed)
	if f, err := s.Recv(); err != nil || f.GetAnswer() == nil {
		t.Errorf("frame = %v, %v; want the answer", f, err)
	}
	if code := child.wait(t, 20*time.Second); code != 0 {
		t.Errorf("exit code = %d; want 0", code)
	}
}

// TestSidecar_ApplicationGone_Exits1: a sidecar whose application refuses a
// connection exits with an error, so that the platform replaces the instance.
func TestSidecar_ApplicationGone_Exits1(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in -short mode")
	}
	app := httptest.NewServer(http.NotFoundHandler())
	defer app.Close()
	child := startSidecar(t, app.URL)
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(child.out.String(), "callouts are taken"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sidecar does not take callouts")
		}
	}
	app.Close()
	if f, err := openCallout(t, child).Recv(); err != nil || f.GetNotDelivered() == nil {
		t.Errorf("frame = %v, %v; want not_delivered", f, err)
	}
	if code := child.wait(t, 20*time.Second); code != 1 {
		t.Errorf("exit code = %d; want 1", code)
	}
	if n := strings.Count(child.out.String(), "the application no longer accepts connections"); n != 1 {
		t.Errorf("the cause is logged %d times; want once", n)
	}
}

// TestSidecar_MissingSetting_Exits1: the log names the setting that is missing,
// and never the value of a secret.
func TestSidecar_MissingSetting_Exits1(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in -short mode")
	}
	child := startSidecar(t, "http://127.0.0.1:1", "CYODA_SIDECAR_CLIENT_SECRET=hidden")
	if code := child.wait(t, 20*time.Second); code != 1 {
		t.Errorf("exit code = %d; want 1", code)
	}
	out := child.out.String()
	if !strings.Contains(out, "CYODA_SIDECAR_CLIENT_ID") || strings.Contains(out, "hidden") {
		t.Errorf("output = %q; want it to name CYODA_SIDECAR_CLIENT_ID and to hold no secret", out)
	}
}
