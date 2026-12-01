package main

import "testing"

func TestParseBudget(t *testing.T) {
	for _, c := range []struct {
		in      string
		bytes   int64
		percent float64
		err     bool
	}{
		{"", 0, 0, false},
		{"100Gi", 100 << 30, 0, false},
		{"30%", 0, 30, false},
		{"0%", 0, 0, true},
		{"120%", 0, 0, true},
		{"x%", 0, 0, true},
		{"lots", 0, 0, true},
	} {
		b, p, err := parseBudget(c.in)
		if (err != nil) != c.err || b != c.bytes || p != c.percent {
			t.Errorf("%q: %d %v %v", c.in, b, p, err)
		}
	}
}
