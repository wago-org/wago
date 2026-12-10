(module
  (type $fn (func (param i32 i32) (result i32)))
  (type $clos (struct (field (ref $fn)) (field i32)))
  (type $cons (struct (field i32) (field (ref null $cons))))

  (func $mul_add (type $fn) (param $env i32) (param $x i32) (result i32)
    (i32.add (i32.mul (local.get $x) (local.get $env)) (i32.const 1))
  )
  (elem declare func $mul_add)

  (func (export "bench_closure_map") (param $n i32) (result i32)
    (local $i i32)
    (local $xs (ref null $cons))
    (local $ys (ref null $cons))
    (local $cl (ref $clos))
    (local $sum i32)
    (local.set $cl (struct.new $clos (ref.func $mul_add) (i32.const 3)))
    ;; Build list 1..n
    (local.set $i (i32.const 1))
    (block $d1
      (loop $L1
        (br_if $d1 (i32.gt_s (local.get $i) (local.get $n)))
        (local.set $xs (struct.new $cons (local.get $i) (local.get $xs)))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $L1)
      )
    )
    ;; Map closure via call_ref into new list ys
    (block $d2
      (loop $L2
        (br_if $d2 (ref.is_null (local.get $xs)))
        (local.set $ys
          (struct.new $cons
            (call_ref $fn
              (struct.get $clos 1 (local.get $cl))
              (struct.get $cons 0 (local.get $xs))
              (struct.get $clos 0 (local.get $cl)))
            (local.get $ys)))
        (local.set $xs (struct.get $cons 1 (local.get $xs)))
        (br $L2)
      )
    )
    ;; Fold sum over ys
    (block $d3
      (loop $L3
        (br_if $d3 (ref.is_null (local.get $ys)))
        (local.set $sum (i32.add (local.get $sum) (struct.get $cons 0 (local.get $ys))))
        (local.set $ys (struct.get $cons 1 (local.get $ys)))
        (br $L3)
      )
    )
    (local.get $sum)
  )
)
