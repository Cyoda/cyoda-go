package grpc

import (
	"strings"
	"testing"
)

// The name goes to the log, and a client can send any.
func TestRPCName(t *testing.T) {
	for in, want := range map[string]string{
		"/org.cyoda.cloud.api.grpc.CloudEventsService/EntityManage": "entityManage",
		"/x/":                           "",
		"no slash":                      "no slash",
		"/x/" + strings.Repeat("a", 64): strings.Repeat("a", 64),
		"/x/" + strings.Repeat("a", 65): strings.Repeat("a", 64) + "...",
	} {
		if got := rpcName(in); got != want {
			t.Errorf("rpcName(%.80q) = %.80q, want %q", in, got, want)
		}
	}
}
