//go:build amd64

package amd64

import (
	"math/rand"
	"testing"
)

func TestDeferredTreeLabelsMatchSeparateUpdates(t *testing.T) {
	s := newStack()
	rng := rand.New(rand.NewSource(50))
	for i := 0; i < 8192; i++ {
		s.reset()
		left := s.testValueElem(storage{kind: deferredStorageKind, slot: rng.Uint32()})
		right := s.testValueElem(storage{kind: deferredStorageKind, slot: rng.Uint32()})
		if i%7 == 0 {
			left.st.kind = stConst
		}
		if i%11 == 0 {
			right.st.kind = stLocalRef
		}
		if i%13 == 0 && left.isDeferred() {
			left.st.slot &^= 0x00ff0000
			left.setChildren(s.id(right), s.id(s.testValueElem(storage{kind: stLocalRef})))
		}
		root := elem{st: storage{kind: deferredStorageKind, slot: rng.Uint32(), meta: uint8(rng.Intn(256))}}
		leftID, rightID := s.id(left), s.id(right)
		if i%3 == 0 {
			rightID = 0
		}
		if i%17 == 0 {
			leftID = 0
		}
		root.setChildren(leftID, rightID)
		reference := root
		reference.setDeferredDepth(1 + max16(deferDepthOf(s.child0(&reference)), deferDepthOf(s.child1(&reference))))
		reference.setRegisterNeed(combineRegisterNeed(s.treeRegisterNeed(s.child0(&reference)), s.treeRegisterNeed(s.child1(&reference)), reference.child1ID() != 0))
		s.labelDeferredNode(&root)
		if root != reference {
			t.Fatalf("case %d: combined=%+v separate=%+v", i, root, reference)
		}
	}
}
