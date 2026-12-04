(module
  (type $point (struct (field i32) (field i64) (field f32)))
  (type $points (array (mut (ref null $point))))
  (global $roots (mut (ref null $points)) (ref.null $points))

  (func (export "fill") (param $count i32)
    (local $index i32)
    (global.set $roots (array.new_default $points (local.get $count)))
    (block $done
      (loop $next
        (br_if $done (i32.ge_u (local.get $index) (local.get $count)))
        (array.set $points (global.get $roots) (local.get $index)
          (struct.new $point
            (local.get $index)
            (i64.add (i64.const 0x1234567890000000) (i64.extend_i32_u (local.get $index)))
            (f32.convert_i32_u (local.get $index))))
        (local.set $index (i32.add (local.get $index) (i32.const 1)))
        (br $next))))

  (func $get (param i32) (result (ref null $point))
    (array.get $points (global.get $roots) (local.get 0)))
  (func (export "fields") (param i32) (result i32 i64 f32)
    (local $p (ref null $point))
    (local.set $p (call $get (local.get 0)))
    (struct.get $point 0 (local.get $p))
    (struct.get $point 1 (local.get $p))
    (struct.get $point 2 (local.get $p)))
  (func (export "same") (param i32 i32) (result i32)
    (ref.eq (call $get (local.get 0)) (call $get (local.get 1))))

  (type $numbers (array (mut i32)))
  (global $copy-source (mut (ref null $numbers)) (ref.null $numbers))
  (global $copy-target (mut (ref null $numbers)) (ref.null $numbers))
  (func (export "copy-setup") (param $src-length i32) (param $dst-length i32)
    (global.set $copy-source (array.new $numbers (i32.const 7) (local.get $src-length)))
    (global.set $copy-target (array.new_default $numbers (local.get $dst-length))))

  (func (export "copy-loop") (param $index i32) (result i32)
    (local $src (ref null $numbers)) (local $dst (ref null $numbers))
    (local.set $src (global.get $copy-source))
    (local.set $dst (global.get $copy-target))
    (loop $copy
      (array.set $numbers (local.get $dst) (local.get $index)
        (array.get $numbers (local.get $src) (local.get $index)))
      (local.set $index (i32.add (local.get $index) (i32.const 1)))
      (br_if $copy (i32.lt_u (local.get $index) (i32.const 37))))
    (local.get $index))

  (func (export "copy-result") (param $index i32) (result i32)
    (array.get $numbers (global.get $copy-target) (local.get $index)))

  (func (export "copy-overlap") (param $dst i32) (param $src i32) (param $count i32) (result i32)
    (local $a (ref null $numbers))
    (local $i i32)
    (loop $warm
      (local.set $a (array.new $numbers (i32.const 0) (i32.const 4)))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $warm (i32.lt_u (local.get $i) (i32.const 12))))
    (array.set $numbers (local.get $a) (i32.const 0) (i32.const 1))
    (array.set $numbers (local.get $a) (i32.const 1) (i32.const 2))
    (array.set $numbers (local.get $a) (i32.const 2) (i32.const 3))
    (array.set $numbers (local.get $a) (i32.const 3) (i32.const 4))
    (array.copy $numbers $numbers (local.get $a) (local.get $dst)
      (local.get $a) (local.get $src) (local.get $count))
    (i32.or
      (i32.add (array.get $numbers (local.get $a) (i32.const 0))
        (i32.shl (array.get $numbers (local.get $a) (i32.const 1)) (i32.const 4)))
      (i32.add (i32.shl (array.get $numbers (local.get $a) (i32.const 2)) (i32.const 8))
        (i32.shl (array.get $numbers (local.get $a) (i32.const 3)) (i32.const 12)))))

  (func (export "copy-vector") (param $dst i32) (param $src i32) (param $count i32) (result i32)
    (local $a (ref null $numbers)) (local $i i32) (local $checksum i32)
    (local.set $a (array.new_default $numbers (i32.const 37)))
    (loop $init
      (array.set $numbers (local.get $a) (local.get $i) (local.get $i))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $init (i32.lt_u (local.get $i) (i32.const 37))))
    (array.copy $numbers $numbers (local.get $a) (local.get $dst)
      (local.get $a) (local.get $src) (local.get $count))
    (local.set $i (i32.const 0))
    (loop $check
      (local.set $checksum (i32.add (i32.mul (local.get $checksum) (i32.const 31))
        (array.get $numbers (local.get $a) (local.get $i))))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $check (i32.lt_u (local.get $i) (i32.const 37))))
    (local.get $checksum))

  (func $weighted-sum (param $a (ref null $numbers)) (result i32)
    (local $i i32) (local $sum i32)
    (loop $next
      (local.set $sum (i32.add (local.get $sum)
        (i32.mul (array.get $numbers (local.get $a) (local.get $i))
          (i32.sub (i32.const 123456789) (i32.mul (local.get $i) (i32.const 17))))))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $next (i32.lt_u (local.get $i) (i32.const 37))))
    (local.get $sum))

  (func (export "weighted-sum") (param $length i32) (result i32)
    (call $weighted-sum (array.new $numbers (i32.const -987654321) (local.get $length))))

  (func (export "weighted-sum-null") (result i32)
    (call $weighted-sum (ref.null $numbers))))
