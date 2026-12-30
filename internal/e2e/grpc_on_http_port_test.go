package e2e_test

import (
	"fmt"
	"net/http"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/cyoda/cyoda-go/app"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// TestGRPCOnHTTPPort: with CYODA_HTTP_SERVE_GRPC a compute node needs the HTTP
// port only. It joins there, gets a processor callout there, and makes a gRPC
// callback there that joins the callout's transaction.
func TestGRPCOnHTTPPort(t *testing.T) {
	h := newCalloutHarness(t, func(cfg *app.Config) { cfg.HTTP.ServeGRPC = true })
	// The harness's own HTTP server puts every request through the OpenAPI
	// validator, which knows no gRPC. From here on REST uses this port too.
	h.grpcAddr = serveHTTPPort(t, h.app.Handler())
	h.baseURL = "http://" + h.grpcAddr
	conn, err := grpc.NewClient(h.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	h.apiConn = conn

	sfx := randSuffix(t)
	parent, child, tag := "grpc-port-parent-"+sfx, "grpc-port-child-"+sfx, "grpc-port-"+sfx
	h.SetupModelWithWorkflow(t, parent, procWorkflowJSON("wf-"+parent, "spawn", "SYNC", map[string]any{"calculationNodesTags": tag}))
	h.SetupModelWithWorkflow(t, child, `{"importMode":"REPLACE","workflows":[{"version":"1.1","name":"wf-child","initialState":"NEW","active":true,"states":{"NEW":{}}}]}`)

	bearer := h.computeBearer(t)
	var childID string
	var outside int // the status of a read outside the transaction, during it
	h.RegisterProc("spawn", func(rc *reqCtx) (map[string]any, error) {
		env, id, err := h.createEntityGRPCAs(bearer, rc.token, child, 1, workflowSampleModel)
		if err != nil || !env.Success {
			return nil, fmt.Errorf("the joined create: %+v, %v", env, err)
		}
		childID = id
		res, err := h.callback(http.MethodGet, "/api/entity/"+id, "", "")
		if err != nil {
			return nil, err
		}
		outside = res.StatusCode
		return nil, nil
	})
	h.AttachCnode(t, cnodeSpec{name: "on-http-port", tags: []string{tag}, script: h.registeredScript})

	env, parentID, err := h.createEntityGRPCAs(h.token(t), "", parent, 1, workflowSampleModel)
	if err != nil || !env.Success {
		t.Fatalf("create the parent: %+v, %v", env, err)
	}
	if state, code := h.GetEntityState(t, parentID); state != "DONE" {
		t.Errorf("the parent's state is %q (%d), want DONE", state, code)
	}
	if outside != http.StatusNotFound {
		t.Errorf("before the commit a read outside the transaction answered %d, want 404", outside)
	}
	if state, code := h.GetEntityState(t, childID); state != "NEW" {
		t.Errorf("the child's state is %q (%d) after the commit, want NEW", state, code)
	}
}

// serveHTTPPort serves h on a port that takes the protocols of the binary's HTTP
// port when it serves gRPC, and returns the address. The time limits, windows and
// pings of the binary's server are not set. All but gRPC passes the OpenAPI
// validator.
func serveHTTPPort(t *testing.T, h http.Handler) string {
	t.Helper()
	lis := listenLoopback(t)
	rest := validated(h)
	srv := &http.Server{Protocols: new(http.Protocols), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if internalgrpc.IsGRPC(r) {
			h.ServeHTTP(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	})}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })
	return lis.Addr().String()
}
