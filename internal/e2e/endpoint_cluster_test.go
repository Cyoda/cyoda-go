package e2e_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// endpoint_cluster_test.go covers who gets a callout: the endpoints of the
// callout's own tenant, dial-in members beside them, and members on a peer.

// TestEndpoint_OtherTenantNeverServed: two tenants have endpoints of one name
// and one tag. Each gets its own tenant's work only. A tenant without an
// endpoint has no compute node, and a compute node that the list names for a
// tenant it does not serve refuses the work.
func TestEndpoint_OtherTenantNeverServed(t *testing.T) {
	const each = 3 // more than one round of a round robin over both
	tenantB, tenantC := uniq("ep-tenant-b"), uniq("ep-tenant-c")
	lisA, lisB := listenLoopback(t), listenLoopback(t)
	urlA, urlB := "http://"+lisA.Addr().String(), "http://"+lisB.Addr().String()
	h := newCalloutHarness(t, withEndpoints(t, calloutTuning(1, 0),
		endpointAt(urlA),
		listedEndpoint{endpointName, tenantB, endpointTag, urlB, "none"},
		listedEndpoint{"misrouted", tenantB, "misrouted", urlA, "none"}))
	received := make(chan string, 10*each)
	serve := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("the callout: %v", err)
				return
			}
			req, err := readPostedCallout(h, r.Header, body)
			if err != nil {
				t.Errorf("the callout: %v", err)
				return
			}
			received <- name + " got " + req.name
			writeJSON(w, `{"requestId":"`+req.replyID+`","success":true}`)
		})
	}
	startSidecar(t, h, lisA, serve("A"), nil)
	clientB, secretB := h.provisionTenant(t, tenantB, "admin-b")
	startSidecar(t, h, lisB, serve("B"), func(cfg *sidecar.Config) {
		cfg.TenantID, cfg.ClientID, cfg.ClientSecret = spi.TenantID(tenantB), clientB, secretB
	})

	model := uniq("ep-order")
	bearers := map[string]string{
		"A": h.token(t),
		"B": h.adminTokenFor(t, tenantB, "admin-b"),
		"C": h.adminTokenFor(t, tenantC, "admin-c"),
	}
	for tenant, bearer := range bearers {
		h.setupModelWithWorkflowAs(t, bearer, model, chainWorkflowJSON("wf", endpointProc("work-of-"+tenant, nil)))
	}
	for range each {
		for _, tenant := range []string{"A", "B"} {
			if _, code, body := h.createEntityAs(t, bearers[tenant], model, 1, workflowSampleModel); code != http.StatusOK {
				t.Errorf("tenant %s: %d %s; want 200", tenant, code, body)
			}
		}
	}
	got := map[string]int{}
	for len(received) > 0 {
		got[<-received]++
	}
	if len(got) != 2 || got["A got work-of-A"] != each || got["B got work-of-B"] != each {
		t.Errorf("callouts: %v; want %d of each tenant at its own endpoint", got, each)
	}

	_, code, body := h.createEntityAs(t, bearers["C"], model, 1, workflowSampleModel)
	assertProblem(t, code, body, http.StatusServiceUnavailable, "NO_COMPUTE_MEMBER_FOR_TAG", true)

	misrouted := uniq("ep-misrouted")
	h.setupModelWithWorkflowAs(t, bearers["B"], misrouted, chainWorkflowJSON("wf",
		procSpec{"work-of-B", "SYNC", map[string]any{"calculationNodesTags": "misrouted", "retryPolicy": "NONE"}}))
	_, code, body = h.createEntityAs(t, bearers["B"], misrouted, 1, workflowSampleModel)
	assertProblem(t, code, body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
	if n := len(received); n != 0 {
		t.Errorf("%d more callouts reached an application, the first: %s; want none", n, <-received)
	}
	for tenant, want := range map[string]int{"A": each, "B": each, "C": 0} {
		if n := h.countEntitiesAs(t, bearers[tenant], model); n != want {
			t.Errorf("tenant %s has %d orders; want %d", tenant, n, want)
		}
	}
	if n := h.countEntitiesAs(t, bearers["B"], misrouted); n != 0 {
		t.Errorf("%d misrouted orders stored; want none", n)
	}
}

// TestEndpoint_CalloutTokenRefusedByTheAPI: the token that shows a compute node
// who calls opens no door of the server. It names no user and no tenant as a
// client's token does, and either is enough to refuse it with 401: the test
// shows that one of the two checks holds.
func TestEndpoint_CalloutTokenRefusedByTheAPI(t *testing.T) {
	tokens := make(chan []string, 1)
	h, node := newHandWrittenHarness(t, nil, func(s *cnodeStream) error {
		tokens <- s.tokens()
		if err := s.take(); err != nil {
			return err
		}
		return s.reply(answerOK())
	})
	model, target := h.orderModel(t, endpointProc("p", nil)), h.childModel(t)
	createOpen(t, h, model, workflowSampleModel)
	got := awaitSignal(t, "the callout", tokens)
	if len(got) != 1 {
		t.Fatalf("the stream came with %d callout tokens; want 1", len(got))
	}
	token := got[0]
	// It is a good one, as a compute node checks it.
	if err := auth.VerifyCalloutToken(token, auth.NewLocalKeySource(h.app.AuthService().KeyStore()), node.url, harnessTenant); err != nil {
		t.Fatalf("the callout token: %v", err)
	}

	for _, r := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/entity/JSON/" + target + "/1", childPayload},
		{http.MethodGet, "/api/entity/" + model + "/1", ""},
		{http.MethodGet, "/api/clients", ""},
	} {
		res, err := h.callbackBearer(r.method, r.path, r.body, "", token)
		if err != nil || res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s: %d %s, %v; want 401", r.method, r.path, res.StatusCode, res.Body, err)
		}
	}
	if _, _, err := h.createEntityGRPCAs(token, "", target, 1, childPayload); status.Code(err) != codes.Unauthenticated {
		t.Errorf("entityManage: %v; want Unauthenticated", err)
	}
	h.requireCount(t, "entities", target, 0)
}

// TestEndpoint_BesideDialInMember: an endpoint and a member that dialled in, both
// with the tag, take turns. When the endpoint is gone the member serves alone.
func TestEndpoint_BesideDialInMember(t *testing.T) {
	const rounds = 3
	h := newEndpointHarness(t, calloutTuning(1, 0), nil)
	h.RegisterProc("p", func(*reqCtx) (map[string]any, error) { return nil, nil })
	member := h.AttachCnode(t, cnodeSpec{name: "member", tags: []string{endpointTag}})
	model := h.orderModel(t, endpointProc("p", nil))
	for range 2 * rounds {
		createOpen(t, h.callbackHarness, model, workflowSampleModel)
	}
	if all, m := len(h.ReceivedCallouts()), len(member.Received()); all != 2*rounds || m != rounds {
		t.Errorf("%d callouts, %d of them at the member; want %d and %d", all, m, 2*rounds, rounds)
	}

	h.stop()
	if err := h.awaitEnd(t); err != nil {
		t.Fatalf("the sidecar ended with %v", err)
	}
	for range 2 {
		createOpen(t, h.callbackHarness, model, workflowSampleModel)
	}
	if n := len(member.Received()); n != rounds+2 {
		t.Errorf("the member got %d callouts; want %d", n, rounds+2)
	}
	h.requireCount(t, "orders", model, 2*rounds+2)
}

// TestEndpointMN_PeerMemberServesWhenEndpointIsDown: two nodes have the same
// list, and its endpoint is down. A member connected to the other node serves
// the callout, and its callback joins the transaction. The other node does not
// try the endpoint again. With retryPolicy NONE the endpoint was the only try,
// and the member gets nothing.
func TestEndpointMN_PeerMemberServesWhenEndpointIsDown(t *testing.T) {
	const orders = 3 // more than one turn of a round robin on the peer
	down := &flakyListener{Listener: listenLoopback(t)}
	down.down.Store(true)
	go func() { _, _ = down.Accept() }() // until the listener is closed
	configure := withEndpoints(t, calloutTuning(3, 0), endpointAt("http://"+down.Addr().String()))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s, gossip := newSchedDB(t), appGossipAddr(t)
	owner := clusterNode(t, s, key, uniq("ep-owner"), gossip, nil, configure)
	peer := clusterNode(t, s, key, uniq("ep-peer"), "127.0.0.1:0", []string{gossip}, configure)
	child := owner.childModel(t)
	member := peer.AttachCnode(t, cnodeSpec{name: "member", tags: []string{endpointTag},
		script: func(_ context.Context, _ receivedCallout, rc *reqCtx) cnodeReply {
			if _, err := createChild(rc, child); err != nil {
				return answerFail(err.Error())
			}
			return answerOK()
		}})
	awaitPeerTag(t, owner, harnessTenant, endpointTag, 1)

	model := owner.orderModel(t, endpointProc("p", nil))
	for range orders {
		createOpen(t, owner, model, workflowSampleModel)
	}
	if n := len(member.Received()); n != orders {
		t.Errorf("the member on the peer got %d callouts; want %d", n, orders)
	}
	if n := down.accepted.Load(); n != orders {
		t.Errorf("%d attempts to connect to the endpoint; want the owner's %d", n, orders)
	}
	owner.requireCount(t, "orders", model, orders)
	owner.requireCount(t, "children", child, orders)

	none := owner.orderModel(t, endpointProc("p", map[string]any{"retryPolicy": "NONE"}))
	_, code, body := owner.CreateEntity(t, none, 1, workflowSampleModel)
	assertProblem(t, code, body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
	if n := len(member.Received()); n != orders {
		t.Errorf("the member on the peer got %d callouts; want no more than %d", n, orders)
	}
	if n := down.accepted.Load(); n != orders+1 {
		t.Errorf("%d attempts to connect to the endpoint; want %d", n, orders+1)
	}
	owner.requireCount(t, "orders", none, 0)
	owner.requireCount(t, "children", child, orders)
}
