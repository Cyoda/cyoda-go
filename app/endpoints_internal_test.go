package app

import "testing"

// The bridge has a goroutine of its own, so a server that needs none has none.
func TestApp_NoEndpointsNothingBuilt(t *testing.T) {
	a := New(DefaultConfig())
	t.Cleanup(func() { _ = a.Close() })
	if a.endpoints != nil || a.grpcOverHTTP != nil || a.closeGRPCOverHTTP != nil {
		t.Errorf("client %v, bridge %v, want neither", a.endpoints, a.grpcOverHTTP)
	}
}
