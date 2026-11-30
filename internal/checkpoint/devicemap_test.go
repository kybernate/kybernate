package checkpoint

import "testing"

func TestParseUUID(t *testing.T) {
	u, err := ParseUUID("GPU-e2543bbe-b20a-40ac-df7e-23ccce0bc475")
	if err != nil {
		t.Fatal(err)
	}
	if u[0] != 0xe2 || u[15] != 0x75 {
		t.Errorf("got %x", u)
	}
	for _, bad := range []string{"", "GPU-1234", "GPU-zz543bbe-b20a-40ac-df7e-23ccce0bc475"} {
		if _, err := ParseUUID(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestParseDeviceMapIsSorted(t *testing.T) {
	pairs, err := ParseDeviceMap(map[string]string{
		"GPU-fb297dcd-51b1-7cf7-2cf4-86e69994fd7a": "GPU-abf377cc-ef37-6ccb-9341-3ddca0857e06",
		"GPU-e2543bbe-b20a-40ac-df7e-23ccce0bc475": "GPU-78aeab43-a668-bb74-4688-30a2ea294398",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 2 || pairs[0].From[0] != 0xe2 || pairs[0].To[0] != 0x78 || pairs[1].From[0] != 0xfb {
		t.Errorf("got %x", pairs)
	}
	if _, err := ParseDeviceMap(map[string]string{"GPU-x": "GPU-y"}); err == nil {
		t.Error("invalid UUIDs: no error")
	}
	if pairs, _ := ParseDeviceMap(nil); len(pairs) != 0 {
		t.Error("nil map gave pairs")
	}
}
