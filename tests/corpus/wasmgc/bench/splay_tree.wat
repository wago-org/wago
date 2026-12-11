(module
  (type $node (struct (field (mut i32)) (field (mut (ref null $node))) (field (mut (ref null $node)))))
  (global $root (mut (ref null $node)) (ref.null $node))

  (func $insert (param $key i32)
    (local $cur (ref null $node))
    (local $n (ref $node))
    (local.set $n (struct.new $node (local.get $key) (ref.null $node) (ref.null $node)))
    (if (ref.is_null (global.get $root))
      (then
        (global.set $root (local.get $n))
        (return)
      )
    )
    (local.set $cur (global.get $root))
    (block $done
      (loop $L
        (if (i32.lt_s (local.get $key) (struct.get $node 0 (local.get $cur)))
          (then
            (if (ref.is_null (struct.get $node 1 (local.get $cur)))
              (then
                (struct.set $node 1 (local.get $cur) (local.get $n))
                (br $done)
              )
              (else
                (local.set $cur (struct.get $node 1 (local.get $cur)))
                (br $L)
              )
            )
          )
          (else
            (if (ref.is_null (struct.get $node 2 (local.get $cur)))
              (then
                (struct.set $node 2 (local.get $cur) (local.get $n))
                (br $done)
              )
              (else
                (local.set $cur (struct.get $node 2 (local.get $cur)))
                (br $L)
              )
            )
          )
        )
      )
    )
  )

  (func $sum (param $n (ref null $node)) (result i32)
    (if (ref.is_null (local.get $n)) (then (return (i32.const 0))))
    (i32.add
      (i32.add
        (struct.get $node 0 (local.get $n))
        (call $sum (struct.get $node 1 (local.get $n))))
      (call $sum (struct.get $node 2 (local.get $n))))
  )

  (func (export "bench_bst") (param $count i32) (result i32)
    (local $i i32)
    (local $rng i32)
    (global.set $root (ref.null $node))
    (local.set $rng (i32.const 1234567))
    (block $done
      (loop $L
        (br_if $done (i32.ge_s (local.get $i) (local.get $count)))
        ;; LCG pseudo-random key
        (local.set $rng (i32.add (i32.mul (local.get $rng) (i32.const 1664525)) (i32.const 1013904223)))
        (call $insert (i32.and (i32.shr_u (local.get $rng) (i32.const 16)) (i32.const 65535)))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $L)
      )
    )
    (call $sum (global.get $root))
  )
)
