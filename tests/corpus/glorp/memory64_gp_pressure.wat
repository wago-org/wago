(module
  (type (;0;) (func (result i32)))
  (memory (;0;) i64 2)
  (export "benchmark" (func 0))
  (func (;0;) (type 0) (result i32)
    (local i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i64 i64 i64 i64 i64 i64)
    i32.const 0
    local.set 10
    loop ;; label = @1
      i32.const 0
      local.set 12
      local.get 7
      drop
      i64.const 0
      local.set 22
      i64.const 0
      local.set 24
      i32.const 0
      local.set 18
      i64.const 0
      local.set 20
      i32.const 0
      local.set 2
      local.get 6
      local.set 3
      i32.const 0
      local.set 13
      i32.const 0
      local.set 15
      i32.const 0
      local.set 16
      i64.const 0
      i32.const 0
      i32.store
      i32.const 0
      i32.const 0
      i32.const 0
      i32.const 43
      i32.rem_u
      i32.const 0
      i32.lt_u
      select
      drop
      i64.const 0
      i32.const 0
      i32.store
      i32.const 0
      local.set 0
      i32.const 0
      local.set 5
      i32.const 0
      local.set 8
      i32.const 0
      local.set 4
      i64.const 0
      local.tee 23
      i32.wrap_i64
      drop
    end
    i32.const 0
  )
)
