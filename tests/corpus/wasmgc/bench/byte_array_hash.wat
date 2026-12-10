(module
  (type $bytes (array (mut i8)))
  (func (export "bench_byte_hash") (param $n i32) (result i32)
    (local $arr (ref $bytes))
    (local $i i32)
    (local $len i32)
    (local $h i32)
    (local.set $arr (array.new_default $bytes (local.get $n)))
    (local.set $len (array.len (local.get $arr)))
    ;; Fill bytes
    (block $d1
      (loop $L1
        (br_if $d1 (i32.ge_s (local.get $i) (local.get $len)))
        (array.set $bytes (local.get $arr) (local.get $i)
          (i32.add (i32.mul (local.get $i) (i32.const 31)) (i32.const 7)))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $L1)
      )
    )
    ;; FNV-1a 32-bit hash over array.get_u
    (local.set $h (i32.const -2128831035))
    (local.set $i (i32.const 0))
    (block $d2
      (loop $L2
        (br_if $d2 (i32.ge_s (local.get $i) (local.get $len)))
        (local.set $h
          (i32.mul
            (i32.xor (local.get $h) (array.get_u $bytes (local.get $arr) (local.get $i)))
            (i32.const 16777619)))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $L2)
      )
    )
    (local.get $h)
  )
)
