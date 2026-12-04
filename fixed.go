package wlx

import "math"

// Fixed is a Wayland signed 24.8 fixed-point number (wl_fixed_t).
type Fixed int32

// FixedFromFloat64 converts a float64 to a Wayland 24.8 fixed-point value,
// matching libwayland's wl_fixed_from_double rounding semantics.
func FixedFromFloat64(v float64) Fixed {
	return Fixed(int32(math.Round(v * 256.0)))
}

// FixedFromInt converts a signed integer to a Wayland 24.8 fixed-point value.
func FixedFromInt(v int32) Fixed {
	return Fixed(v * 256)
}

// Float64 converts f to a float64.
func (f Fixed) Float64() float64 {
	return float64(f) / 256.0
}

// Int truncates f toward zero to an int32, matching wl_fixed_to_int.
func (f Fixed) Int() int32 {
	return int32(f) / 256
}
