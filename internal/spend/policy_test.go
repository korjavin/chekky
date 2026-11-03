package spend

import "testing"

func TestExactMagnitude(t *testing.T) {
	for _, tc := range []struct {
		in, amount string
		normalized bool
	}{
		{"-33.8500", "33.8500", true}, {"33.8500", "33.8500", false},
		{"0", "0", false}, {"0.000000", "0.000000", false}, {"-0.00", "0.00", true}, {"-0", "0", true},
		{"-123456789012.000001", "123456789012.000001", true}, {"1.2", "1.2", false},
	} {
		t.Run(tc.in, func(t *testing.T) {
			in := tc.in
			got := Resolve(&in)
			if got == nil || *got != (Effective{tc.amount, tc.normalized}) || in != tc.in {
				t.Fatalf("incorrect projection: %+v", got)
			}
		})
	}
	for _, in := range []string{"", "+33.85", "01", "-01.00", ".2", "1.", "1e3", "1,20", " 1", "1\n", "NaN", "--1", "１２", "1234567890123", "0.1234567"} {
		if Resolve(&in) != nil {
			t.Errorf("accepted invalid decimal %q", in)
		}
	}
	if Resolve(nil) != nil {
		t.Fatal("absent total became zero")
	}
}
