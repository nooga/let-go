package vm

import (
	"math"
	"testing"
)

func TestToIntFloatSpecialValues(t *testing.T) {
	tests := []struct {
		name string
		in   Value
		want int
	}{
		{name: "float nan", in: Float(math.NaN()), want: 0},
		{name: "float positive infinity", in: Float(math.Inf(1)), want: math.MaxInt},
		{name: "float negative infinity", in: Float(math.Inf(-1)), want: math.MinInt},
		{name: "float32 nan", in: Float32(float32(math.NaN())), want: 0},
		{name: "float32 positive infinity", in: Float32(float32(math.Inf(1))), want: math.MaxInt},
		{name: "float32 negative infinity", in: Float32(float32(math.Inf(-1))), want: math.MinInt},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ToInt(tt.in)
			if !ok {
				t.Fatal("ToInt returned ok=false")
			}
			if got != tt.want {
				t.Fatalf("ToInt(%v) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

// NaN is unordered against a Ratio or a BigDecimal: every comparison answers
// false, as it does against an Int, a Float or a BigInt (#1160).
func TestNaNIsUnorderedAgainstRatioAndBigDecimal(t *testing.T) {
	nan := Float(math.NaN())
	others := []struct {
		name string
		v    Value
	}{
		{name: "ratio", v: NewRatioFromInts(1, 2)},
		{name: "bigdecimal", v: NewBigDecimalFromInt64(1)},
	}
	cmps := []struct {
		name string
		fn   func(a, b Value) (bool, error)
	}{
		{name: "<", fn: NumLt},
		{name: "<=", fn: NumLe},
		{name: ">", fn: NumGt},
		{name: ">=", fn: NumGe},
		{name: "==", fn: func(a, b Value) (bool, error) { return NumEquivalent(a, b), nil }},
	}
	for _, o := range others {
		for _, c := range cmps {
			pairs := []struct {
				name string
				a, b Value
			}{
				{name: o.name + " " + c.name + " NaN", a: o.v, b: nan},
				{name: "NaN " + c.name + " " + o.name, a: nan, b: o.v},
			}
			for _, pair := range pairs {
				t.Run(pair.name, func(t *testing.T) {
					got, err := c.fn(pair.a, pair.b)
					if err != nil {
						t.Fatalf("(%s %v %v) error: %v", c.name, pair.a, pair.b, err)
					}
					if got {
						t.Fatalf("(%s %v %v) = true, want false", c.name, pair.a, pair.b)
					}
				})
			}
		}
	}
}
