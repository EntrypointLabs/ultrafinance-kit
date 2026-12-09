package marketclass

import "testing"

// TestOf checks each kind of symbol lands in the class the console shows it under.
func TestOf(t *testing.T) {
	cases := map[string]string{
		"BTC-PERP":    Crypto,
		"SOL/USDC":    Crypto,
		"kBONK":       Crypto,
		"AAPLx/USDC":  Stocks,
		"NVDAx":       Stocks,
		"PAXG-PERP":   Commodities,
		"xau":         Commodities,
		"EUR-PERP":    Forex,
		"EURUSD":      Forex,
		"USDJPY-PERP": Forex,
		"USDXYZ":      Crypto,
	}
	for symbol, want := range cases {
		if got := Of(symbol, ""); got != want {
			t.Errorf("Of(%q) = %q, want %q", symbol, got, want)
		}
	}
}

// TestOfVenueClass checks the venue's own class name wins over the symbol and an unknown name falls back to it.
func TestOfVenueClass(t *testing.T) {
	cases := []struct{ symbol, venueClass, want string }{
		{"NVDA-PERP", "equities", Stocks},
		{"NVDA-PERP", " Equities ", Stocks},
		{"XYZ-PERP", "fx", Forex},
		{"BTC-PERP", "commodities", Commodities},
		{"PAXG-PERP", "memes", Commodities},
		{"BTC-PERP", "memes", Crypto},
	}
	for _, c := range cases {
		if got := Of(c.symbol, c.venueClass); got != c.want {
			t.Errorf("Of(%q, %q) = %q, want %q", c.symbol, c.venueClass, got, c.want)
		}
	}
}

// TestClasses checks every class Of can return is listed.
func TestClasses(t *testing.T) {
	if len(Classes()) != 4 {
		t.Fatalf("Classes() = %v, want four classes", Classes())
	}
}
