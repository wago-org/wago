;; Reads and writes of f32 and f64 arrays, in and outside loops.
(module
  (type $f32s (array (mut f32)))
  (type $f64s (array (mut f64)))

  ;; Fills an array, updates it and reads it back in a loop: sum of 3 * i + 1.
  (func (export "f32-loop") (param $len i32) (param $n i32) (result f64)
    (local $a (ref $f32s)) (local $b (ref $f32s)) (local $i i32) (local $sum f32)
    (local.set $a (array.new_default $f32s (local.get $len)))
    (local.set $b (array.new $f32s (f32.const 1) (local.get $len)))
    (loop $next
      (if (i32.lt_u (local.get $i) (local.get $n)) (then
        (array.set $f32s (local.get $a) (local.get $i) (f32.convert_i32_u (local.get $i)))
        (array.set $f32s (local.get $a) (local.get $i)
          (f32.mul (array.get $f32s (local.get $a) (local.get $i)) (f32.const 3)))
        (local.set $sum (f32.add (local.get $sum)
          (f32.add (array.get $f32s (local.get $a) (local.get $i))
                   (array.get $f32s (local.get $b) (local.get $i)))))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $next))))
    (f64.promote_f32 (local.get $sum)))

  ;; Reads and writes outside a loop. The index is used again afterwards.
  (func (export "f32-direct") (param $len i32) (param $i i32) (result f64)
    (local $a (ref $f32s))
    (local.set $a (array.new $f32s (f32.const 2) (local.get $len)))
    (array.set $f32s (local.get $a) (local.get $i)
      (f32.add (array.get $f32s (local.get $a) (local.get $i)) (f32.const 0.5)))
    (f64.add
      (f64.promote_f32 (array.get $f32s (local.get $a) (local.get $i)))
      (f64.convert_i32_u (local.get $i))))

  ;; Changes the index after it has been checked, so it has to be checked again.
  (func (export "f32-moved-get") (param $len i32) (param $step i32) (result f64)
    (local $a (ref $f32s)) (local $i i32) (local $sum f32) (local $turn i32)
    (local.set $a (array.new $f32s (f32.const 1) (local.get $len)))
    (loop $next
      (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i))))
      (local.set $i (i32.add (local.get $i) (local.get $step)))
      (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i))))
      (local.set $i (i32.const 0))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (f64.promote_f32 (local.get $sum)))
  (func (export "f32-moved-set") (param $len i32) (param $step i32) (result f64)
    (local $a (ref $f32s)) (local $i i32) (local $turn i32)
    (local.set $a (array.new $f32s (f32.const 1) (local.get $len)))
    (loop $next
      (array.set $f32s (local.get $a) (local.get $i) (f32.const 5))
      (local.set $i (i32.add (local.get $i) (local.get $step)))
      (array.set $f32s (local.get $a) (local.get $i) (f32.const 6))
      (local.set $i (i32.const 0))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (f64.promote_f32 (array.get $f32s (local.get $a) (local.get $step))))

  ;; Checks the index in only one arm, so the read after the arms has to check it.
  (func (export "f32-one-arm") (param $len i32) (param $i i32) (param $read i32) (result f64)
    (local $a (ref $f32s)) (local $sum f32) (local $turn i32)
    (local.set $a (array.new $f32s (f32.const 1) (local.get $len)))
    (loop $next
      (if (local.get $read) (then
        (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i))))))
      (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i))))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (f64.promote_f32 (local.get $sum)))

  ;; Fills an array, updates it and reads it back in a loop: sum of 3 * i + 1.
  (func (export "f64-loop") (param $len i32) (param $n i32) (result f64)
    (local $a (ref $f64s)) (local $b (ref $f64s)) (local $i i32) (local $sum f64)
    (local.set $a (array.new_default $f64s (local.get $len)))
    (local.set $b (array.new $f64s (f64.const 1) (local.get $len)))
    (loop $next
      (if (i32.lt_u (local.get $i) (local.get $n)) (then
        (array.set $f64s (local.get $a) (local.get $i) (f64.convert_i32_u (local.get $i)))
        (array.set $f64s (local.get $a) (local.get $i)
          (f64.mul (array.get $f64s (local.get $a) (local.get $i)) (f64.const 3)))
        (local.set $sum (f64.add (local.get $sum)
          (f64.add (array.get $f64s (local.get $a) (local.get $i))
                   (array.get $f64s (local.get $b) (local.get $i)))))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $next))))
    (local.get $sum))

  ;; Reads and writes outside a loop. The index is used again afterwards.
  (func (export "f64-direct") (param $len i32) (param $i i32) (result f64)
    (local $a (ref $f64s))
    (local.set $a (array.new $f64s (f64.const 2) (local.get $len)))
    (array.set $f64s (local.get $a) (local.get $i)
      (f64.add (array.get $f64s (local.get $a) (local.get $i)) (f64.const 0.5)))
    (f64.add
      (array.get $f64s (local.get $a) (local.get $i))
      (f64.convert_i32_u (local.get $i))))

  ;; Changes the index after it has been checked, so it has to be checked again.
  (func (export "f64-moved-get") (param $len i32) (param $step i32) (result f64)
    (local $a (ref $f64s)) (local $i i32) (local $sum f64) (local $turn i32)
    (local.set $a (array.new $f64s (f64.const 1) (local.get $len)))
    (loop $next
      (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i))))
      (local.set $i (i32.add (local.get $i) (local.get $step)))
      (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i))))
      (local.set $i (i32.const 0))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (local.get $sum))
  (func (export "f64-moved-set") (param $len i32) (param $step i32) (result f64)
    (local $a (ref $f64s)) (local $i i32) (local $turn i32)
    (local.set $a (array.new $f64s (f64.const 1) (local.get $len)))
    (loop $next
      (array.set $f64s (local.get $a) (local.get $i) (f64.const 5))
      (local.set $i (i32.add (local.get $i) (local.get $step)))
      (array.set $f64s (local.get $a) (local.get $i) (f64.const 6))
      (local.set $i (i32.const 0))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (array.get $f64s (local.get $a) (local.get $step)))

  ;; Checks the index in only one arm, so the read after the arms has to check it.
  (func (export "f64-one-arm") (param $len i32) (param $i i32) (param $read i32) (result f64)
    (local $a (ref $f64s)) (local $sum f64) (local $turn i32)
    (local.set $a (array.new $f64s (f64.const 1) (local.get $len)))
    (loop $next
      (if (local.get $read) (then
        (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i))))))
      (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i))))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (local.get $sum))

  ;; Jumps over the first check, or takes the other arm.
  (func (export "f32-skipped") (param $len i32) (param $i i32) (param $skip i32) (result f64)
    (local $a (ref $f32s)) (local $sum f32) (local $turn i32)
    (local.set $a (array.new $f32s (f32.const 1) (local.get $len)))
    (loop $next
      (block $after
        (br_if $after (local.get $skip))
        (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i)))))
      (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i))))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (f64.promote_f32 (local.get $sum)))
  (func (export "f32-other-arm") (param $len i32) (param $i i32) (param $first i32) (result f64)
    (local $a (ref $f32s)) (local $sum f32) (local $turn i32)
    (local.set $a (array.new $f32s (f32.const 1) (local.get $len)))
    (loop $next
      (if (local.get $first)
        (then (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i)))))
        (else (local.set $sum (f32.add (local.get $sum) (array.get $f32s (local.get $a) (local.get $i))))))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (f64.promote_f32 (local.get $sum)))

  ;; Jumps over the first check, or takes the other arm.
  (func (export "f64-skipped") (param $len i32) (param $i i32) (param $skip i32) (result f64)
    (local $a (ref $f64s)) (local $sum f64) (local $turn i32)
    (local.set $a (array.new $f64s (f64.const 1) (local.get $len)))
    (loop $next
      (block $after
        (br_if $after (local.get $skip))
        (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i)))))
      (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i))))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (local.get $sum))
  (func (export "f64-other-arm") (param $len i32) (param $i i32) (param $first i32) (result f64)
    (local $a (ref $f64s)) (local $sum f64) (local $turn i32)
    (local.set $a (array.new $f64s (f64.const 1) (local.get $len)))
    (loop $next
      (if (local.get $first)
        (then (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i)))))
        (else (local.set $sum (f64.add (local.get $sum) (array.get $f64s (local.get $a) (local.get $i))))))
      (br_if $next (i32.lt_u (local.tee $turn (i32.add (local.get $turn) (i32.const 1))) (i32.const 3))))
    (local.get $sum))
)
