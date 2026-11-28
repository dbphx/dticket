package core

import "testing"

func TestValidQid(t *testing.T) {
	for _, ok := range []string{"main", "01a220cb-18a2-734c-9ba4-a5f9d11ca26a"} {
		if !ValidQid(ok) {
			t.Errorf("%q must be valid", ok)
		}
	}
	for _, bad := range []string{"", "a:b", "*", "01A220CB-18A2-734C-9BA4-A5F9D11CA26A", "Main", "01a220cb-18a2-734c-9ba4-a5f9d11ca26"} {
		if ValidQid(bad) {
			t.Errorf("%q must be refused", bad)
		}
	}
}
