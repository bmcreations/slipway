package tailnet

import (
	"errors"
	"testing"
)

func TestParseName(t *testing.T) {
	data := []byte(`{
		"Self": {"DNSName": "mac.example.ts.net.", "TailscaleIPs": ["2001:db8::1", "192.0.2.1"]},
		"Peer": {"k": {"DNSName": "phone.example.ts.net.", "TailscaleIPs": ["2001:db8::2"]}}
	}`)
	for host, want := range map[string]string{
		"mac.example.ts.net":   "192.0.2.1",
		"MAC.example.ts.net.":  "192.0.2.1",
		"phone.example.ts.net": "2001:db8::2",
	} {
		got, err := ParseName(data, host)
		if err != nil || got.String() != want {
			t.Errorf("ParseName(%q) = %v, %v; want %s", host, got, err, want)
		}
	}
	for _, host := range []string{"other.example.ts.net", ""} {
		if _, err := ParseName(data, host); !errors.Is(err, ErrNoName) {
			t.Errorf("ParseName(%q) err = %v, want ErrNoName", host, err)
		}
	}
	if _, err := ParseName([]byte("not json"), "mac.example.ts.net"); err == nil {
		t.Error("unparseable status: no error")
	}
}
