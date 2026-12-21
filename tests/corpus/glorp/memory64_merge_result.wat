;; SPDX-License-Identifier: MIT
;; Reduced from glorp v3/cross-compiler/rolling-origin-regression-clang-wasm3
;; at commit 9cd88ae438571e6ef7837c8fe3fed1d3255f2338.
;; See LICENSE in this directory.
(module
  (type (;0;) (func (result i32)))
  (memory (;0;) i64 2)
  (export "benchmark" (func 0))
  (func (;0;) (type 0) (result i32)
    (local i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i32 i64 i64)
    nop
    nop
    i32.const 17
    drop
    loop ;; label = @1
      nop
      local.get 12
      local.set 17
      nop
      nop
      nop
      i32.const 0
      local.set 0
      i32.const 0
      drop
      nop
      nop
      nop
      i32.const 0
      local.set 9
      i32.const 0
      local.set 5
      loop ;; label = @2
        local.get 17
        local.tee 6
        i32.const 0
        i32.const 641
        i32.div_u
        i32.const 0
        i32.add
        i32.mul
        drop
        i32.const 0
        local.set 10
        block (result i32) ;; label = @3
          block ;; label = @4
            local.get 0
            i32.const 5
            i32.lt_s
            br_if 0 (;@4;)
            local.get 0
            local.tee 3
            i32.const 0
            i32.le_s
            if (result i32) ;; label = @5
              i32.const 0
            else
              local.get 9
              i32.const 0
              i32.sub
              i32.const 1
              i32.shl
              local.get 3
              i32.div_s
            end
            local.get 6
            i32.const 0
            i32.sub
            i32.mul
            i32.const 1
            i32.div_s
            i32.const 1
            i32.add
            local.tee 3
            i32.const 2
            i32.shl
            i32.const 0
            i32.add
            i32.const 0
            i32.sub
            i32.const 16777213
            i32.rem_s
            local.set 2
            i32.const 0
            br_if 0 (;@4;)
            i32.const 1
            local.set 9
            nop
            nop
            nop
            i32.const 0
            br 1 (;@3;)
          end
          i64.const 0
          drop
          local.get 0
          i32.const 1
          i32.add
        end
        local.set 0
        i32.const 1
        drop
        i64.const 0
        drop
        local.get 17
        local.set 17
        nop
        nop
        nop
        i32.const 0
        local.set 4
        nop
        nop
        nop
        nop
        local.get 5
        i32.const 1
        i32.add
        local.tee 5
        i32.const 8192
        i32.ne
        br_if 0 (;@2;)
      end
      i32.const 1
      local.set 12
      i32.const 0
      drop
      nop
      nop
      nop
      local.get 7
      i32.const 1
      i32.add
      local.tee 7
      i32.const 32
      i32.ne
      br_if 0 (;@1;)
    end
    local.get 2
  )
)
