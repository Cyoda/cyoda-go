package memory_test

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/memory"
)

var benchStates = []string{"NEW", "OPEN", "HELD", "PAID", "SENT", "DONE"}

// benchHistory is a tenant whose one model holds entities live entities of
// the given number of versions each. mid is the instant of the history's
// middle.
type benchHistory struct {
	factory *memory.StoreFactory
	store   spi.EntityStore
	tm      spi.TransactionManager
	ctx     context.Context
	ref     spi.ModelRef
	mid     time.Time
	next    int
}

func newBenchHistory(b *testing.B, entities, versions int) *benchHistory {
	b.Helper()
	f := memory.NewStoreFactory()
	b.Cleanup(func() { _ = f.Close() })
	ctx := ctxWithTenant("tenant-bench")
	store, err := f.EntityStore(ctx)
	if err != nil {
		b.Fatal(err)
	}
	h := &benchHistory{
		factory: f, store: store, tm: f.GetTransactionManager(), ctx: ctx,
		ref: spi.ModelRef{EntityName: "Order", ModelVersion: "1"},
	}
	for v := range versions {
		if v == versions/2 {
			if h.mid, err = h.tm.ConsistencyTime(ctx); err != nil {
				b.Fatal(err)
			}
		}
		for range entities {
			h.save(b, entities)
		}
	}
	if versions == 1 {
		if h.mid, err = h.tm.ConsistencyTime(ctx); err != nil {
			b.Fatal(err)
		}
	}
	return h
}

// save writes the next version of the next entity, round-robin.
func (h *benchHistory) save(b *testing.B, entities int) {
	i := h.next
	h.next++
	if _, err := h.store.Save(h.ctx, &spi.Entity{
		Meta: spi.EntityMeta{
			ID:       fmt.Sprintf("%08x-0000-4000-8000-000000000000", uint32(i%entities)*2654435761),
			ModelRef: h.ref,
			State:    benchStates[(i+i/entities)%len(benchStates)],
		},
		Data: []byte(`{"v":1}`),
	}); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkModelReadByHistory reads a model of 2,000 entities whose history
// grows. The time of a read must not follow the number of versions.
func BenchmarkModelReadByHistory(b *testing.B) {
	const entities = 2000
	for _, versions := range []int{1, 10, 100} {
		h := newBenchHistory(b, entities, versions)
		_, txCtx, err := h.tm.Begin(h.ctx)
		if err != nil {
			b.Fatal(err)
		}
		reads := []struct {
			name string
			read func() error
		}{
			{"CountAsAt", func() error { _, err := h.store.Count(h.ctx, h.ref, &h.mid); return err }},
			{"CountByStateAsAt", func() error { _, err := h.store.CountByState(h.ctx, h.ref, nil, &h.mid); return err }},
			{"PageAsAt", func() error { _, err := h.store.GetPage(h.ctx, h.ref, 20, entities/2, &h.mid); return err }},
			{"PageCurrent", func() error { _, err := h.store.GetPage(h.ctx, h.ref, 20, entities/2, nil); return err }},
			{"PageInTx", func() error { _, err := h.store.GetPage(txCtx, h.ref, 20, entities/2, nil); return err }},
			{"IterateAsAt", func() error {
				it, err := h.store.Iterate(h.ctx, h.ref, spi.Filter{}, spi.IterateOptions{PointInTime: &h.mid})
				if err != nil {
					return err
				}
				for it.Next() {
				}
				return it.Err()
			}},
		}
		for _, r := range reads {
			b.Run(fmt.Sprintf("%s/versions=%d", r.name, versions), func(b *testing.B) {
				for b.Loop() {
					if err := r.read(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkSaveByModelSize writes one version of an entity of a model of the
// given size, and reports the heap a version keeps.
func BenchmarkSaveByModelSize(b *testing.B) {
	for _, entities := range []int{1000, 100_000} {
		b.Run(fmt.Sprintf("entities=%d", entities), func(b *testing.B) {
			h := newBenchHistory(b, entities, 1)
			before := heapInUse()
			for b.Loop() {
				h.save(b, entities)
			}
			b.ReportMetric(float64(heapInUse()-before)/float64(b.N), "heap-B/op")
			runtime.KeepAlive(h)
		})
	}
}

func heapInUse() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// BenchmarkModelReadInLargeTx reads a model of 10,000 entities in a
// transaction that has written a number of them.
func BenchmarkModelReadInLargeTx(b *testing.B) {
	const entities = 10_000
	for _, written := range []int{1, 10_000} {
		h := newBenchHistory(b, entities, 1)
		_, txCtx, err := h.tm.Begin(h.ctx)
		if err != nil {
			b.Fatal(err)
		}
		committed := h.ctx
		h.ctx = txCtx
		for range written {
			h.save(b, entities)
		}
		h.ctx = committed
		b.Run(fmt.Sprintf("Count/written=%d", written), func(b *testing.B) {
			for b.Loop() {
				if _, err := h.store.Count(txCtx, h.ref, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("Page/written=%d", written), func(b *testing.B) {
			for b.Loop() {
				if _, err := h.store.GetPage(txCtx, h.ref, 20, entities/2, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("Search/written=%d", written), func(b *testing.B) {
			for b.Loop() {
				if _, err := h.store.Search(txCtx, spi.Filter{}, spi.SearchOptions{ModelName: h.ref.EntityName, ModelVersion: h.ref.ModelVersion, Limit: entities}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
