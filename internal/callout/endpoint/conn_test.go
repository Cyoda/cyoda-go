package endpoint_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

const inMemory = "http://cnode.test"

// inMemoryClient returns a client whose endpoint is in this process, so that
// synctest's clock drives both. A connection takes one stream at a time.
func inMemoryClient(t *testing.T) *endpoint.Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	serveCnode(t, lis, readyThenWait, grpc.MaxConcurrentStreams(1))
	c := newClient(t, endpoint.Options{})
	c.UseDialer(func(ctx context.Context) (net.Conn, error) { return lis.DialContext(ctx) })
	return c
}

// burst opens n streams at the same time.
func burst(t *testing.T, c *endpoint.Client, n int) []internalgrpc.EndpointStream {
	t.Helper()
	streams := make([]internalgrpc.EndpointStream, n)
	var wg sync.WaitGroup
	for i := range streams {
		wg.Go(func() {
			s, err := c.Open(t.Context(), at(inMemory))
			if err != nil {
				t.Errorf("Open: %v", err)
				return
			}
			streams[i] = s
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return streams
}

func closeStreams(streams []internalgrpc.EndpointStream) {
	for _, s := range streams {
		s.Close()
	}
}

// A node that goes quiet after a burst of callouts keeps nothing of it.
func TestConnections_IdleOnesAreDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := inMemoryClient(t)
		closeStreams(burst(t, c, 40))
		time.Sleep(endpoint.IdleTime - time.Second)
		if got := c.Connections(); got != 40 {
			t.Errorf("%d connections before the idle time is over, want 40", got)
		}
		time.Sleep(2 * time.Second)
		if got := c.Connections(); got != 0 {
			t.Errorf("%d connections after the idle time, want none", got)
		}
	})
}

// Each use starts the idle time anew.
func TestConnections_IdleTimeStartsAfterTheLastStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := inMemoryClient(t)
		for range 3 {
			closeStreams(burst(t, c, 1))
			time.Sleep(endpoint.IdleTime - time.Second)
			if got := c.Connections(); got != 1 {
				t.Fatalf("%d connections, want the first one still", got)
			}
		}
	})
}

// A stream that takes a connection at the moment its idle time ends either gets
// it for good or gets another one.
func TestConnections_StreamsWhileTheyExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := inMemoryClient(t)
		for round := range 200 {
			closeStreams(burst(t, c, 8))
			// Only a connection on which the other end was heard lately is
			// taken again, so that is made the case at the last moment.
			time.Sleep(endpoint.IdleTime - 1)
			c.LastHeard(0)
			time.Sleep(1)
			streams := burst(t, c, 8)
			synctest.Wait()
			for _, s := range streams {
				select {
				case <-endpoint.Ended(s):
					t.Fatalf("round %d: the connection of a stream was closed", round)
				default:
				}
			}
			// A stream outlives the idle time.
			time.Sleep(2 * endpoint.IdleTime)
			if got := c.Connections(); got != 8 {
				t.Fatalf("round %d: %d connections for 8 streams", round, got)
			}
			closeStreams(streams)
		}
	})
}

// A stream that closes after the client did leaves nothing either.
func TestConnections_CloseDuringTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := inMemoryClient(t)
		streams := burst(t, c, 8)
		closeStreams(streams[:4])
		time.Sleep(endpoint.IdleTime / 2)
		running := c.Expiries()
		c.Close()
		closeStreams(streams[4:])
		synctest.Wait()
		if got := running(); got != 0 {
			t.Errorf("%d connections still wait for the end of their idle time", got)
		}
		if got := c.Connections(); got != 0 {
			t.Errorf("%d connections after Close, want none", got)
		}
	})
}
