package memory

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

func treeEntity(id string, version int64) *spi.Entity {
	return &spi.Entity{Meta: spi.EntityMeta{ID: id, Version: version}}
}

// checkTree fails unless t is ordered by id, sized and balanced.
func checkTree(t *testing.T, root *entityTree) {
	t.Helper()
	var last string
	var walk func(n *entityTree) int
	walk = func(n *entityTree) int {
		if n == nil {
			return 0
		}
		l := walk(n.left)
		if id := n.entity.Meta.ID; id <= last {
			t.Fatalf("id %q follows %q", id, last)
		} else {
			last = id
		}
		r := walk(n.right)
		if n.size != l+r+1 {
			t.Fatalf("size of %q = %d, want %d", n.entity.Meta.ID, n.size, l+r+1)
		}
		if l+1 > 3*(r+1) || r+1 > 3*(l+1) {
			t.Fatalf("node %q is out of balance: %d left, %d right", n.entity.Meta.ID, l, r)
		}
		return n.size
	}
	walk(root)
}

func treeRows(root *entityTree) []*spi.Entity {
	rows := []*spi.Entity{}
	root.walk(func(e *spi.Entity) bool { rows = append(rows, e); return true })
	return rows
}

// TestEntityTree_RandomWrites compares the tree with a map after every write,
// and every earlier root with what it held when it was made.
func TestEntityTree_RandomWrites(t *testing.T) {
	type kept struct {
		root *entityTree
		rows []*spi.Entity
	}
	for seed := range uint64(20) {
		rnd := rand.New(rand.NewPCG(seed, 753))
		var root *entityTree
		want := map[string]*spi.Entity{}
		var history []kept
		for step := range 600 {
			id := fmt.Sprintf("e%03d", rnd.IntN(120))
			// Phases of growth and of shrinking, down to an empty tree.
			if rnd.IntN(10) < 2+6*((step/150)%2) {
				next := root.without(id)
				if want[id] == nil && next != root {
					t.Fatalf("seed %d step %d: removing an absent id made a new tree", seed, step)
				}
				root = next
				delete(want, id)
			} else {
				e := treeEntity(id, int64(step))
				root = root.with(e)
				want[id] = e
			}
			checkTree(t, root)
			rows := modelRows(want)
			if got := treeRows(root); !slices.Equal(got, rows) {
				t.Fatalf("seed %d step %d: tree holds %d rows, want %d", seed, step, len(got), len(rows))
			}
			if root.get(id) != want[id] {
				t.Fatalf("seed %d step %d: get(%s) = %v", seed, step, id, root.get(id))
			}
			history = append(history, kept{root, rows})
		}
		for i, k := range history {
			if !slices.Equal(treeRows(k.root), k.rows) {
				t.Fatalf("seed %d: the tree of step %d changed after it was made", seed, i)
			}
		}
	}
}

// TestEntityTree_OrderedInsertAndDrain covers the orders that unbalance a
// tree most: ascending and descending ids, and removal from one end.
func TestEntityTree_OrderedInsertAndDrain(t *testing.T) {
	const n = 2000
	for _, step := range []int{1, -1} {
		var root *entityTree
		start := 0
		if step < 0 {
			start = n - 1
		}
		for i := range n {
			root = root.with(treeEntity(fmt.Sprintf("e%05d", start+step*i), 1))
			checkTree(t, root)
		}
		for i := range n {
			root = root.without(fmt.Sprintf("e%05d", i))
			checkTree(t, root)
		}
		if root != nil {
			t.Fatalf("%d entities left", root.len())
		}
	}
}

func TestEntityTree_Page(t *testing.T) {
	var root *entityTree
	for i := range 50 {
		root = root.with(treeEntity(fmt.Sprintf("e%02d", i), 1))
	}
	all := treeRows(root)
	const maxInt = int(^uint(0) >> 1)
	for _, offset := range []int{0, 1, 7, 49, 50, 51, maxInt} {
		for _, limit := range []int{1, 3, 50, 51, maxInt} {
			lo := min(offset, len(all))
			hi := lo + min(limit, len(all)-lo)
			if got := root.page(limit, offset); !slices.Equal(got, all[lo:hi]) {
				t.Errorf("page(limit %d, offset %d) = %d rows, want %d", limit, offset, len(got), hi-lo)
			}
		}
	}
	if got := (*entityTree)(nil).page(5, 0); len(got) != 0 {
		t.Errorf("a page of an empty tree has %d rows", len(got))
	}
}
