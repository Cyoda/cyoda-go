package memory

import spi "github.com/cyoda/cyoda-go-spi"

// entityTree is an immutable set of entities ordered byte-wise by id. nil is
// the empty tree. with and without return a new tree that shares every node
// they did not have to change, so an earlier tree stays as it was and is read
// without a lock.
//
// It is a weight-balanced tree: at every node, neither side weighs more than
// treeDelta times the other, where a side weighs its size plus one. The size
// that balances the tree also finds a page by its offset.
type entityTree struct {
	entity      *spi.Entity
	left, right *entityTree
	size        int
}

// treeDelta and treeGamma are the pair for which a single or double rotation
// restores the balance after every insert and every removal (Hirai and
// Yamamoto, "Balancing weight-balanced trees", 2011).
const (
	treeDelta = 3
	treeGamma = 2
)

func (t *entityTree) len() int {
	if t == nil {
		return 0
	}
	return t.size
}

func (t *entityTree) weight() int { return t.len() + 1 }

func newTree(l *entityTree, e *spi.Entity, r *entityTree) *entityTree {
	return &entityTree{entity: e, left: l, right: r, size: l.len() + r.len() + 1}
}

// balanced is newTree for sides of which one has gained or lost one entity
// since they were in balance.
func balanced(l *entityTree, e *spi.Entity, r *entityTree) *entityTree {
	switch {
	case r.weight() > treeDelta*l.weight():
		if r.left.weight() < treeGamma*r.right.weight() {
			return newTree(newTree(l, e, r.left), r.entity, r.right)
		}
		m := r.left
		return newTree(newTree(l, e, m.left), m.entity, newTree(m.right, r.entity, r.right))
	case l.weight() > treeDelta*r.weight():
		if l.right.weight() < treeGamma*l.left.weight() {
			return newTree(l.left, l.entity, newTree(l.right, e, r))
		}
		m := l.right
		return newTree(newTree(l.left, l.entity, m.left), m.entity, newTree(m.right, e, r))
	}
	return newTree(l, e, r)
}

// get returns the entity with the given id, or nil.
func (t *entityTree) get(id string) *spi.Entity {
	for t != nil {
		switch tid := t.entity.Meta.ID; {
		case id < tid:
			t = t.left
		case id > tid:
			t = t.right
		default:
			return t.entity
		}
	}
	return nil
}

// with returns the tree with e in it, in place of any entity of e's id.
func (t *entityTree) with(e *spi.Entity) *entityTree {
	if t == nil {
		return newTree(nil, e, nil)
	}
	switch id := t.entity.Meta.ID; {
	case e.Meta.ID < id:
		return balanced(t.left.with(e), t.entity, t.right)
	case e.Meta.ID > id:
		return balanced(t.left, t.entity, t.right.with(e))
	}
	return newTree(t.left, e, t.right)
}

// without returns the tree without the entity of the given id: t itself when
// it holds none.
func (t *entityTree) without(id string) *entityTree {
	if t == nil {
		return nil
	}
	switch tid := t.entity.Meta.ID; {
	case id < tid:
		l := t.left.without(id)
		if l == t.left {
			return t
		}
		return balanced(l, t.entity, t.right)
	case id > tid:
		r := t.right.without(id)
		if r == t.right {
			return t
		}
		return balanced(t.left, t.entity, r)
	}
	switch {
	case t.left == nil:
		return t.right
	case t.right == nil:
		return t.left
	}
	// The next entity takes the place of the removed one.
	r, next := t.right.withoutFirst()
	return balanced(t.left, next, r)
}

// withoutFirst returns a tree that is not empty without its first entity, and
// that entity.
func (t *entityTree) withoutFirst() (*entityTree, *spi.Entity) {
	if t.left == nil {
		return t.right, t.entity
	}
	l, first := t.left.withoutFirst()
	return balanced(l, t.entity, t.right), first
}

// walk calls yield for each entity in id order until it returns false, and
// reports whether it reached the end.
func (t *entityTree) walk(yield func(*spi.Entity) bool) bool {
	return t == nil || t.left.walk(yield) && yield(t.entity) && t.right.walk(yield)
}

// walkFrom is walk without the first offset entities.
func (t *entityTree) walkFrom(offset int, yield func(*spi.Entity) bool) bool {
	switch {
	case offset <= 0:
		return t.walk(yield)
	case offset >= t.len():
		return true
	case offset > t.left.len():
		return t.right.walkFrom(offset-t.left.len()-1, yield)
	}
	return t.left.walkFrom(offset, yield) && yield(t.entity) && t.right.walk(yield)
}

// page returns the entities at [offset, offset+limit) in id order, not
// copied. limit is at least 1 and offset at least 0.
func (t *entityTree) page(limit, offset int) []*spi.Entity {
	n := min(limit, max(t.len()-offset, 0))
	rows := make([]*spi.Entity, 0, n)
	if n == 0 {
		return rows
	}
	t.walkFrom(offset, func(e *spi.Entity) bool {
		rows = append(rows, e)
		return len(rows) < n
	})
	return rows
}
