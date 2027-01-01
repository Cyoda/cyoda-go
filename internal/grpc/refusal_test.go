package grpc

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	cyodaschemas "github.com/cyoda/cyoda-go/docs/cyoda/schema"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/common/commontest"
)

// publishedSchema compiles the published schema with the given title.
func publishedSchema(t *testing.T, title string) *jsonschema.Schema {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	err := fs.WalkDir(cyodaschemas.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".json" {
			return err
		}
		raw, err := cyodaschemas.FS.ReadFile(p)
		if err != nil {
			return err
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return err
		}
		return compiler.AddResource(cyodaschemas.BaseID+p, doc)
	})
	if err != nil {
		t.Fatalf("failed to register the schema tree: %v", err)
	}
	schema, err := compiler.Compile(cyodaschemas.BaseID + schemaTitles(t)[title])
	if err != nil {
		t.Fatalf("failed to compile %s: %v", title, err)
	}
	return schema
}

// refusing answers every request with one refusal.
func refusing(appErr *common.AppError, code codes.Code) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { WriteRefusal(w, r, appErr, code) })
}

func TestWriteRefusal_EnvelopeIsSchemaValid(t *testing.T) {
	appErr := common.Operational(http.StatusGone, common.ErrCodeCalloutSuperseded, "the callout has ended")
	client := cyodapb.NewCloudEventsServiceClient(grpcClientOf(t, refusing(appErr, codes.FailedPrecondition), 0))
	ctx := callbackContext(t)
	for name, call := range fourRPCs(client) {
		ce, err := call(ctx)
		if err != nil {
			t.Errorf("%s: %v, want the error envelope", name, err)
			continue
		}
		wantRefusalEnvelope(t, name, ce, common.ErrCodeCalloutSuperseded)
		inst, err := jsonschema.UnmarshalJSON(strings.NewReader(ce.GetTextData()))
		if err != nil {
			t.Fatalf("%s: the envelope is not JSON: %v", name, err)
		}
		if err := publishedSchema(t, ce.Type).Validate(inst); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWriteRefusal_RetryableEnvelope(t *testing.T) {
	appErr := common.Operational(http.StatusBadGateway, common.ErrCodeCalloutSuperseded, "not reached").AsRetryable()
	client := cyodapb.NewCloudEventsServiceClient(grpcClientOf(t, refusing(appErr, codes.Unavailable), 0))
	ce, err := client.EntityManage(callbackContext(t), &cepb.CloudEvent{})
	if err != nil {
		t.Fatalf("entityManage: %v", err)
	}
	fault, _ := parseResponsePayload(t, ce)["error"].(map[string]any)
	if fault["retryable"] != true {
		t.Errorf("error = %v, want retryable", fault)
	}
}

func TestWriteRefusal_Status(t *testing.T) {
	appErr := common.Operational(http.StatusGone, common.ErrCodeCalloutSuperseded, "100% \"ended\"\nfor gut: ü")
	client := cyodapb.NewCloudEventsServiceClient(grpcClientOf(t, refusing(appErr, codes.FailedPrecondition), 0))
	ctx := callbackContext(t)
	_, unary := client.EntityModelManage(ctx, &cepb.CloudEvent{})
	stream, err := client.StartStreaming(ctx)
	if err != nil {
		t.Fatalf("startStreaming: %v", err)
	}
	_, streaming := stream.Recv()
	for name, err := range map[string]error{"entityModelManage": unary, "startStreaming": streaming} {
		if s := status.Convert(err); s.Code() != codes.FailedPrecondition || s.Message() != appErr.Message {
			t.Errorf("%s: %v %q, want FailedPrecondition %q", name, s.Code(), s.Message(), appErr.Message)
		}
	}
}

func TestWriteRefusal_REST(t *testing.T) {
	appErr := common.Operational(http.StatusGone, common.ErrCodeCalloutSuperseded, "the callout has ended")
	w := httptest.NewRecorder()
	// The path of an RPC without the content type of gRPC is a REST request.
	WriteRefusal(w, httptest.NewRequest(http.MethodPost, cyodapb.CloudEventsService_EntityManage_FullMethodName, nil), appErr, codes.FailedPrecondition)
	resp := w.Result()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusGone || ct != "application/problem+json" {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("answered %d %s %s", resp.StatusCode, ct, body)
	}
	commontest.ExpectErrorCode(t, resp, common.ErrCodeCalloutSuperseded)
}
