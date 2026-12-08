package nodeagent

import (
	"errors"
	"testing"
)

func TestParseBudget(t *testing.T) {
	total := func() (int64, error) { return 64 << 30, nil }
	for _, c := range []struct {
		in   string
		want int64
		err  bool
	}{
		{"", 0, false},
		{"200Gi", 200 << 30, false},
		{"50%", 32 << 30, false},
		{"12.5%", 8 << 30, false},
		{"0%", 0, true},
		{"101%", 0, true},
		{"much", 0, true},
	} {
		got, err := parseBudget(c.in, total)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("%q: %d %v", c.in, got, err)
		}
	}
	if _, err := parseBudget("50%", func() (int64, error) { return 0, errors.New("no meminfo") }); err == nil {
		t.Error("a share of an unknown total was accepted")
	}
}

func TestValidate(t *testing.T) {
	valid := Config{NodeName: "n1", DeviceStrategy: "cdi", DevicePlugin: true, Leases: true}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]Config{
		"no node name":          {DeviceStrategy: "cdi"},
		"unknown strategy":      {NodeName: "n1", DeviceStrategy: "magic"},
		"leases without plugin": {NodeName: "n1", DeviceStrategy: "cdi", Leases: true},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
