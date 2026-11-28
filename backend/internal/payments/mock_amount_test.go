package payments

import "testing"

func TestGroupVND(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1.000", 500000: "500.000", 1500000: "1.500.000", -2300000: "-2.300.000"} {
		if got := groupVND(in); got != want {
			t.Errorf("groupVND(%d) = %q, want %q", in, got, want)
		}
	}
}
