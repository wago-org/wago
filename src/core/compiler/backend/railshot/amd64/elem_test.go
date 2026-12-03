//go:build amd64

package amd64

func testValueElem(st storage) *elem {
	e := &elem{}
	e.setElemKind(ekValue)
	e.st = st
	return e
}

func (s *stack) testDeferredElem(op wOp, typ machineType, arg0, arg1 *elem) *elem {
	e := s.alloc()
	e.arg0, e.arg1 = s.id(arg0), s.id(arg1)
	e.setElemKind(ekDeferred)
	e.setDeferredOp(op)
	e.setValueType(typ)
	return e
}

func (s *stack) testValueElem(st storage) *elem {
	e := s.alloc()
	e.st = st
	return e
}
