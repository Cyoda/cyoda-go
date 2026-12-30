package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// endpoint_callback_test.go covers the callbacks an application makes through
// its sidecar, over REST and over gRPC: with the pass of a callout on the
// callout's own stream, without one at the server's public address.

// callbackDoor is one way to call back. create returns the new entity's id, or
// an error that says how the callback was refused. An empty bearer sends no
// Authorization.
type callbackDoor struct {
	name   string
	create func(h *callbackHarness, bearer, pass, model, payload string) (id string, err error)
	// read returns the entity's name and whether the door found the entity.
	read func(h *callbackHarness, pass, id string) (name string, found bool, err error)
	// most is the largest entity, in bytes, that the test sends.
	most int
}

// anEnvelope is room for what a request or an answer holds beside an entity.
const anEnvelope = 4 << 10

func callbackDoors() []callbackDoor {
	return []callbackDoor{
		{
			name: "REST",
			create: func(h *callbackHarness, bearer, pass, model, payload string) (string, error) {
				res, err := h.callbackBearer(http.MethodPost, "/api/entity/JSON/"+model+"/1", payload, pass, bearer)
				if err != nil {
					return "", err
				}
				if res.StatusCode != http.StatusOK {
					return "", fmt.Errorf("%d %.300s", res.StatusCode, res.Body)
				}
				return parseCreatedEntityID(res.Body), nil
			},
			read: func(h *callbackHarness, pass, id string) (string, bool, error) {
				res, err := h.callback(http.MethodGet, "/api/entity/"+id, "", pass)
				switch {
				case err != nil:
					return "", false, err
				case res.StatusCode == http.StatusNotFound && problemErrorCode(res.Body) == "ENTITY_NOT_FOUND":
					return "", false, nil
				case res.StatusCode != http.StatusOK:
					return "", false, fmt.Errorf("%d %.300s", res.StatusCode, res.Body)
				}
				return entityDataField(res.Body, "name"), true, nil
			},
			most: 10<<20 - anEnvelope, // of the limit of a REST request
		},
		{
			name: "gRPC",
			create: func(h *callbackHarness, bearer, pass, model, payload string) (string, error) {
				env, id, err := h.createEntityGRPCAs(bearer, pass, model, 1, payload)
				if err == nil && !env.Success {
					err = errors.New(describeEnv(env))
				}
				return id, err
			},
			read: func(h *callbackHarness, pass, id string) (string, bool, error) {
				ce, err := h.getEntityGRPCRaw(id, pass)
				if err != nil {
					return "", false, err
				}
				if _, message := entityResponseErrorFields(ce); strings.HasPrefix(message, "ENTITY_NOT_FOUND:") {
					return "", false, nil
				}
				ok, data, err := parseEntityResponse(ce)
				if err != nil || !ok {
					return "", false, fmt.Errorf("the read was refused: %.300s, %v", ce.GetTextData(), err)
				}
				name, _ := data["name"].(string)
				return name, true, nil
			},
			most: 4<<20 - anEnvelope, // of the limit of a gRPC request
		},
	}
}

// eachCallbackDoor runs test for both doors.
func eachCallbackDoor(t *testing.T, test func(t *testing.T, door callbackDoor)) {
	for _, door := range callbackDoors() {
		t.Run(door.name, func(t *testing.T) { test(t, door) })
	}
}

// registerFor registers, for each door, a processor that calls back through it,
// and returns the processor's name for a door.
func registerFor(h *endpointHarness, name string, fn func(rc *reqCtx, door callbackDoor) (map[string]any, error)) func(callbackDoor) string {
	of := func(door callbackDoor) string { return name + "-" + door.name }
	for _, door := range callbackDoors() {
		h.RegisterProc(of(door), func(rc *reqCtx) (map[string]any, error) { return fn(rc, door) })
	}
	return of
}

// requireRead checks that door finds the entity named name, or that it does not
// find it when name is "".
func requireRead(h *callbackHarness, door callbackDoor, pass, id, name string) error {
	got, found, err := door.read(h, pass, id)
	if err != nil {
		return err
	}
	if found != (name != "") || got != name {
		return fmt.Errorf("the read found the entity: %t, with a name of %d bytes; want one of %d", found, len(got), len(name))
	}
	return nil
}

// TestEndpointCallback_JoinedAndCommitted: a callback with the pass writes and
// reads in the callout's transaction. A callback without it does not see the
// write before the commit. After the commit it is there for everybody.
func TestEndpointCallback_JoinedAndCommitted(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	child := h.childModel(t)
	created := make(chan string, 1)
	proc := registerFor(h, "joined", func(rc *reqCtx, door callbackDoor) (map[string]any, error) {
		id, err := door.create(rc.h, "", rc.token, child, childPayload)
		if err != nil {
			return nil, err
		}
		if err := requireRead(rc.h, door, rc.token, id, "child"); err != nil {
			return nil, fmt.Errorf("with the pass: %w", err)
		}
		if err := requireRead(rc.h, door, "", id, ""); err != nil {
			return nil, fmt.Errorf("without the pass: %w", err)
		}
		created <- id
		return nil, nil
	})
	eachCallbackDoor(t, func(t *testing.T, door callbackDoor) {
		model := h.orderModel(t, endpointProc(proc(door), nil))
		id := createOpen(t, h.callbackHarness, model, workflowSampleModel)
		requireState(t, h.callbackHarness, id, "DONE")
		requireState(t, h.callbackHarness, awaitSignal(t, "the child", created), "STORED")
	})
}

// TestEndpointCallback_UndoneWhenTheCalloutFails: what a joined callback wrote
// goes with the operation.
func TestEndpointCallback_UndoneWhenTheCalloutFails(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	child := h.childModel(t)
	created := make(chan string, 1)
	proc := registerFor(h, "undone", func(rc *reqCtx, door callbackDoor) (map[string]any, error) {
		id, err := door.create(rc.h, "", rc.token, child, childPayload)
		if err != nil {
			return nil, err
		}
		created <- id
		return nil, errors.New("declined on purpose")
	})
	eachCallbackDoor(t, func(t *testing.T, door callbackDoor) {
		model := h.orderModel(t, endpointProc(proc(door), nil))
		_, code, body := h.CreateEntity(t, model, 1, workflowSampleModel)
		if pd := assertProblem(t, code, body, http.StatusBadRequest, "WORKFLOW_FAILED", false); !strings.Contains(pd.Detail, "declined on purpose") {
			t.Fatalf("detail = %q; want the application's own words", pd.Detail)
		}
		if err := requireRead(h.through, door, "", awaitSignal(t, "the child", created), ""); err != nil {
			t.Errorf("after the rollback: %v", err)
		}
		h.requireCount(t, "children", child, 0)
		h.requireCount(t, "orders", model, 0)
	})
}

// sidecarSupersededDetail is the sidecar's own text for the pass of a callout
// that it does not work on.
const sidecarSupersededDetail = "the callout this transaction token belongs to has ended or was given to another compute node"

// TestEndpointCallback_LateIs410: the pass of a callout that has ended is
// refused on every door, although the transaction is still open for the next
// callout, whose pass works. The server would refuse it with the same code; the
// text shows that the sidecar did.
func TestEndpointCallback_LateIs410(t *testing.T) {
	release := make(chan struct{})
	releaseNow := closeOnce(release)
	t.Cleanup(releaseNow)
	h := newEndpointHarness(t, nil, scriptedApp(func(ctx context.Context, call receivedCallout, _ *reqCtx) cnodeReply {
		if call.Name == "second" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return answerOK()
	}))
	late, control := h.childModel(t), h.childModel(t)
	target, auditBefore := committedTarget(t, h.callbackHarness, uniq("ep-target"))
	model := h.orderModel(t, endpointProc("first", nil), endpointProc("second", nil))
	done := h.createOrder(model)
	calls := h.AwaitCallouts(t, 2, endpointSoon)
	ended, current := calls[0].Pass(), calls[1].Pass()

	assertRefusedOnAllDoors(t, h.through, ended, late, target, http.StatusGone, "CALLOUT_SUPERSEDED", sidecarSupersededDetail, ended)
	assertUpdateRefused(t, h.through, ended, target, http.StatusGone, "CALLOUT_SUPERSEDED")
	if err := manageModels(h.through, ended); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an RPC without an error envelope: %v; want FailedPrecondition", err)
	}
	for _, door := range callbackDoors() {
		if _, err := door.create(h.through, "", current, control, childPayload); err != nil {
			t.Errorf("%s with the pass of the open callout: %v", door.name, err)
		}
	}

	releaseNow()
	if res := awaitCreate(t, done, endpointSoon); res.status != http.StatusOK {
		t.Fatalf("create: %d %s; want 200", res.status, res.body)
	}
	h.requireCount(t, "entities of the open callout", control, len(callbackDoors()))
	assertNothingLanded(t, h.callbackHarness, target, auditBefore, late)
}

// manageModels calls the entityModelManage RPC with pass and returns its error.
func manageModels(h *callbackHarness, pass string) error {
	ce, err := internalgrpc.NewCloudEvent(internalgrpc.EntityModelGetAllRequest, map[string]any{"id": "models"})
	if err != nil {
		return err
	}
	_, err = cyodapb.NewCloudEventsServiceClient(h.apiConn).EntityModelManage(h.grpcCtx(pass), ce)
	return err
}

// TestEndpointCallback_OutsideTheTransaction: a callback without the pass goes to
// the server's public address and is a request of its own. What it wrote stays
// when the operation fails.
func TestEndpointCallback_OutsideTheTransaction(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	logs, child := h.childModel(t), h.childModel(t)
	logged := make(chan string, 1)
	proc := registerFor(h, "outside", func(rc *reqCtx, door callbackDoor) (map[string]any, error) {
		id, err := door.create(rc.h, "", "", logs, childPayload)
		if err != nil {
			return nil, err
		}
		if _, err := door.create(rc.h, "", rc.token, child, childPayload); err != nil {
			return nil, err
		}
		logged <- id
		return nil, errors.New("declined on purpose")
	})
	eachCallbackDoor(t, func(t *testing.T, door callbackDoor) {
		model := h.orderModel(t, endpointProc(proc(door), nil))
		_, code, body := h.CreateEntity(t, model, 1, workflowSampleModel)
		if pd := assertProblem(t, code, body, http.StatusBadRequest, "WORKFLOW_FAILED", false); !strings.Contains(pd.Detail, "declined on purpose") {
			t.Fatalf("detail = %q; want the application's own words", pd.Detail)
		}
		requireState(t, h.callbackHarness, awaitSignal(t, "the log entry", logged), "STORED")
		h.requireCount(t, "children", child, 0)
		h.requireCount(t, "orders", model, 0)
	})
}

// TestEndpointCallback_PublicAddressFails: a callback without the pass finds the
// server's public address closed, or loses it after the request was sent. The
// answer says which, by whether to send it again; a callback with the pass needs
// no public address.
func TestEndpointCallback_PublicAddressFails(t *testing.T) {
	const wantCode = "CALLBACK_FORWARD_FAILED"
	closed := listenLoopback(t)
	breaks := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	t.Cleanup(breaks.Close)

	callouts := listenLoopback(t)
	h := newCalloutHarness(t, withEndpoints(t, nil, endpointAt("http://"+callouts.Addr().String())))
	// The callout token is checked with the server's keys, which such a sidecar
	// could not read, and it has no server to get a token of its own from.
	at := func(address string) func(*sidecar.Config) {
		return func(cfg *sidecar.Config) {
			cfg.CyodaURL, cfg.CyodaGRPCURL = address, address
			cfg.ClientID, cfg.ClientSecret = "", ""
			cfg.CallerCheck = sidecar.CallerCheckNone
		}
	}
	application := scriptedApp(h.registeredScript)
	s := startSidecar(t, h, callouts, application, at("http://"+closed.Addr().String()))
	through := s.callbacksOf(t)
	application.attach(h, through)
	lost := startSidecar(t, h, listenLoopback(t), application, at(breaks.URL)).callbacksOf(t)
	_ = closed.Close() // last, or the system could give the port to another listener
	bearer, child := h.computeBearer(t), h.childModel(t)
	joined := make(chan error, len(callbackDoors()))
	h.RegisterProc("p", func(rc *reqCtx) (map[string]any, error) {
		for _, door := range callbackDoors() {
			_, err := door.create(rc.h, bearer, rc.token, child, childPayload)
			joined <- err
		}
		return nil, nil
	})
	path := "/api/entity/JSON/" + child + "/1"

	res, err := through.callbackBearer(http.MethodPost, path, childPayload, "", bearer)
	if err != nil {
		t.Fatal(err)
	}
	assertProblem(t, res.StatusCode, res.Body, http.StatusBadGateway, wantCode, true)
	assertNoLeak(t, "the answer", res.Body, []string{closed.Addr().String()})
	if err := manageModels(through, ""); status.Code(err) != codes.Unavailable {
		t.Errorf("gRPC: %v; want Unavailable", err)
	}

	res, err = lost.callbackBearer(http.MethodPost, path, childPayload, "", bearer)
	if err != nil {
		t.Fatal(err)
	}
	assertProblem(t, res.StatusCode, res.Body, http.StatusBadGateway, wantCode, false)

	createOpen(t, h, h.orderModel(t, endpointProc("p", nil)), workflowSampleModel)
	for _, door := range callbackDoors() {
		if err := awaitSignal(t, "the callback", joined); err != nil {
			t.Errorf("%s with the pass: %v", door.name, err)
		}
	}
	h.requireCount(t, "children", child, len(callbackDoors()))
}

// TestEndpointCallback_TenMiB: entities near the limit of each door cross the
// stream in both directions, as the callout's own entity, as a callback and as
// the answer to one.
func TestEndpointCallback_TenMiB(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	child := h.childModel(t)
	created := make(chan string, 1)
	large := func(door callbackDoor, fill string) string { return strings.Repeat(fill, door.most) }
	payload := func(name string) string { return `{"name":"` + name + `","amount":1,"status":"new"}` }
	proc := registerFor(h, "large", func(rc *reqCtx, door callbackDoor) (map[string]any, error) {
		if rc.entityData["name"] != large(door, "o") {
			return nil, errors.New("the callout does not carry the whole entity")
		}
		id, err := door.create(rc.h, "", rc.token, child, payload(large(door, "c")))
		if err != nil {
			return nil, err
		}
		if err := requireRead(rc.h, door, rc.token, id, large(door, "c")); err != nil {
			return nil, err
		}
		created <- id
		data := cloneData(rc.entityData)
		data["name"] = large(door, "a")
		return data, nil
	})
	eachCallbackDoor(t, func(t *testing.T, door callbackDoor) {
		model := h.orderModel(t, endpointProc(proc(door), nil))
		id, code, body := h.CreateEntity(t, model, 1, payload(large(door, "o")))
		if code != http.StatusOK {
			t.Fatalf("create: %d %.500s", code, body)
		}
		if h.GetEntityData(t, id)["name"] != large(door, "a") {
			t.Error("the order does not hold what the application answered")
		}
		if h.GetEntityData(t, awaitSignal(t, "the child", created))["name"] != large(door, "c") {
			t.Error("the child does not hold what the callback sent")
		}
	})
}

// TestEndpointCallback_SlowReader: a callback whose answer nobody reads holds up
// neither the other callbacks nor the callout, and giving it up harms nothing.
// The end of the server's request cannot be seen from here;
// TestCallbacks_CancelReachesCyoda in internal/sidecar shows it, on a stream too.
func TestEndpointCallback_SlowReader(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	child := h.childModel(t)
	large := createOpen(t, h.callbackHarness, child, `{"name":"`+strings.Repeat("x", 10<<20-anEnvelope)+`","amount":1,"status":"new"}`)
	h.RegisterProc("slow", func(rc *reqCtx) (map[string]any, error) {
		ctx, giveUp := context.WithCancel(context.Background())
		defer giveUp()
		// Straight to the sidecar: the validator's server would take a part of the
		// answer in.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.callbackPort+"/api/entity/"+large, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Tx-Token", rc.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("the large read: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("the large read answered %d", resp.StatusCode)
		}
		if _, err := createChild(rc, child); err != nil {
			return nil, fmt.Errorf("beside the slow reader: %w", err)
		}
		giveUp()
		_, err = createChild(rc, child)
		return nil, err
	})
	model := h.orderModel(t, endpointProc("slow", nil))
	createOpen(t, h.callbackHarness, model, workflowSampleModel)
	h.requireCount(t, "children", child, 3)
}

// TestEndpointCallback_AuditNamesTheClient: a write names the sidecar's client
// as its executor. A joined one is for the user of the operation, one outside
// is the client's own, and one with an Authorization of the application's is for
// the user that names.
func TestEndpointCallback_AuditNamesTheClient(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	child := h.childModel(t)
	client := h.computeCred.id
	alice := oboTokenOn(t, h.baseURL, h.token(t), "alice")
	created := make(chan []string, 1)
	proc := registerFor(h, "audited", func(rc *reqCtx, door callbackDoor) (map[string]any, error) {
		var ids []string
		for _, w := range []struct{ bearer, pass string }{{"", rc.token}, {"", ""}, {alice, ""}} {
			id, err := door.create(rc.h, w.bearer, w.pass, child, childPayload)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		created <- ids
		return nil, nil
	})
	eachCallbackDoor(t, func(t *testing.T, door callbackDoor) {
		model := h.orderModel(t, endpointProc(proc(door), nil))
		createOpen(t, h.callbackHarness, model, workflowSampleModel)
		ids := awaitSignal(t, "the callbacks", created)
		change := func(i int) map[string]any { return findChangeByType(h.getChanges(t, ids[i]), "CREATE") }
		assertAttribution(t, change(0), "joined", attrServiceID, "service", "service", client)
		assertAttribution(t, change(1), "outside", client, "service", "service", client)
		assertAttribution(t, change(2), "with the application's token", "alice", "user", "service", oboClientOf(t, alice))
	})
}

// TestEndpointTunnel_ForeignPass: a callback on a callout's stream must carry the
// pass of that callout. The pass of another open callout of the same tenant,
// valid everywhere else, is refused on every door, and so is no pass.
func TestEndpointTunnel_ForeignPass(t *testing.T) {
	const detail = "must carry that callout's transaction token"
	release := make(chan struct{})
	releaseNow := closeOnce(release)
	t.Cleanup(releaseNow)
	streams := make(chan *cnodeStream, 3)
	h, _ := newHandWrittenHarness(t, nil, func(s *cnodeStream) error {
		if err := s.take(); err != nil {
			return err
		}
		streams <- s
		select {
		case <-release:
		case <-s.ctx().Done():
		}
		return s.reply(answerOK())
	})
	refused, control := h.childModel(t), h.childModel(t)
	target, auditBefore := committedTarget(t, h, uniq("ep-target"))
	model := h.orderModel(t, endpointProc("p", nil))
	var orders []<-chan createEntityResult
	for range 3 {
		orders = append(orders, h.createOrder(model))
	}
	rest, rpc, other := awaitSignal(t, "a callout", streams), awaitSignal(t, "a callout", streams), awaitSignal(t, "a callout", streams)
	foreign := other.req.rc.token

	// The HTTP callbacks go on one stream and the gRPC ones on another; the pass
	// is foreign to both.
	bearer := h.computeBearer(t)
	onStreams := rest.overREST(bearer)
	overGRPC, err := rpc.overGRPC(bearer)
	if err != nil {
		t.Fatalf("gRPC client: %v", err)
	}
	onStreams.apiConn = overGRPC.apiConn

	assertRefusedOnAllDoors(t, onStreams, foreign, refused, target, http.StatusForbidden, "FORBIDDEN", detail, foreign)
	assertUpdateRefused(t, onStreams, foreign, target, http.StatusForbidden, "FORBIDDEN")
	for name, pass := range map[string]string{"a foreign pass": foreign, "no pass": ""} {
		if err := manageModels(onStreams, pass); status.Code(err) != codes.PermissionDenied {
			t.Errorf("entityModelManage with %s: %v; want PermissionDenied", name, err)
		}
	}
	for _, door := range callbackDoors() {
		if _, err := door.create(onStreams, bearer, "", refused, childPayload); err == nil || !strings.Contains(err.Error(), "FORBIDDEN") {
			t.Errorf("%s without a pass: %v; want FORBIDDEN", door.name, err)
		}
	}
	// The foreign pass is a good one, and so are the streams.
	for name, c := range map[string]struct {
		h    *callbackHarness
		door callbackDoor
		pass string
	}{
		"the foreign pass at the public door": {h, callbackDoors()[0], foreign},
		"the REST stream's own pass":          {onStreams, callbackDoors()[0], rest.req.rc.token},
		"the gRPC stream's own pass":          {onStreams, callbackDoors()[1], rpc.req.rc.token},
	} {
		if _, err := c.door.create(c.h, bearer, c.pass, control, childPayload); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	releaseNow()
	for _, done := range orders {
		if res := awaitCreate(t, done, endpointSoon); res.status != http.StatusOK {
			t.Errorf("create: %d %s; want 200", res.status, res.body)
		}
	}
	h.requireCount(t, "entities of the callouts themselves", control, 3)
	assertNothingLanded(t, h, target, auditBefore, refused)
}
