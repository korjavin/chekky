package contracts

import "testing"

func TestDecimal(t *testing.T) {
	for _, value := range []Decimal{"0", "-0.01", "1.250", "9007199254740993.00000000001"} {
		if err := value.Validate(); err != nil {
			t.Fatalf("%s: %v", value, err)
		}
	}
	for _, value := range []Decimal{"", "1e3", "1,25", "NaN", ".5", "1.", "01", "+1", " 1"} {
		if value.Validate() == nil {
			t.Fatalf("accepted %q", value)
		}
	}
}
