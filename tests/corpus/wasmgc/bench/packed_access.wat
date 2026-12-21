(module
  (type $a8 (array (mut i8)))
  (type $a16 (array (mut i16)))
  (type $item (struct (field i32)))
  (type $items (array (mut (ref null $item))))

  (func $byte (result (ref $a8))
    i32.const 255
    i32.const 1
    array.new $a8)
  (func $half (result (ref $a16))
    i32.const 32768
    i32.const 1
    array.new $a16)

  (func (export "signed8") (result i32)
    call $byte
    i32.const 0
    array.get_s $a8)
  (func (export "unsigned8") (result i32)
    call $byte
    i32.const 0
    array.get_u $a8)
  (func (export "signed16") (result i32)
    call $half
    i32.const 0
    array.get_s $a16)
  (func (export "unsigned16") (result i32)
    call $half
    i32.const 0
    array.get_u $a16)
  (func (export "set8") (result i32)
    (local $a (ref $a8))
    call $byte
    local.set $a
    local.get $a
    i32.const 0
    i32.const 173
    array.set $a8
    local.get $a
    i32.const 0
    array.get_u $a8)
  (func (export "set16") (result i32)
    (local $a (ref $a16))
    call $half
    local.set $a
    local.get $a
    i32.const 0
    i32.const 4660
    array.set $a16
    local.get $a
    i32.const 0
    array.get_u $a16)
  (func (export "reference") (result i32)
    i32.const 37
    struct.new $item
    i32.const 1
    array.new $items
    i32.const 0
    array.get $items
    struct.get $item 0)
  (func (export "bounds") (result i32)
    call $byte
    i32.const 1
    array.get_u $a8)
)
