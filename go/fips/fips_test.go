package fips

import "testing"

func TestCheckProviders(t *testing.T) {
	const (
		base  = "  base\n    name: OpenSSL Base Provider\n    version: 3.5.5\n    status: active\n"
		fips  = "  fips\n    name: OpenSSL FIPS Provider\n    version: 3.5.9\n    status: active\n"
		other = "  default\n    name: OpenSSL Default Provider\n    version: 3.5.5\n    status: active\n"
	)
	for output, ok := range map[string]bool{
		"Providers:\n" + base + fips:         true,
		"Providers:\n" + fips:                true,
		"Providers:\n" + other:               false,
		"Providers:\n" + base + other + fips: false,
		"Providers:\n" + base:                false,
		"":                                   false,
	} {
		if err := checkProviders(output); (err == nil) != ok {
			t.Errorf("checkProviders(%q) = %v", output, err)
		}
	}
}
