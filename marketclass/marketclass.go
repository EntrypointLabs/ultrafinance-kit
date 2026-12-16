// Package marketclass sorts a market into the asset class leverage caps are set for. The venue's own class name wins
// when it gives one (a venue may call its stock perps equities); otherwise the symbol decides: gold as commodities,
// currencies and their dollar pairs as forex, tokenized stocks such as AAPLx as stocks and everything else as crypto.
// The rule is the one the console's Markets page groups by, so a cap set for a class covers the markets shown under it.
package marketclass

import (
	"regexp"
	"strings"
)

// These are the asset classes a market can fall into.
const (
	Crypto      = "crypto"
	Stocks      = "stocks"
	Commodities = "commodities"
	Forex       = "forex"
)

// gold holds the bases that count as gold.
var gold = map[string]bool{"XAU": true, "XAUT": true, "PAXG": true, "GOLD": true, "GLD": true, "GLDX": true}

// currencies holds the bases that count as currencies.
var currencies = map[string]bool{"EUR": true, "GBP": true, "JPY": true, "AUD": true, "CAD": true, "CHF": true, "NZD": true}

// venueClasses maps each class name a venue gives its markets to the class caps are set for.
var venueClasses = map[string]string{"crypto": Crypto, "equities": Stocks, "stocks": Stocks, "commodities": Commodities, "forex": Forex, "fx": Forex}

// stockToken matches a tokenized stock base such as AAPLx.
var stockToken = regexp.MustCompile(`^[A-Z0-9]+x$`)

// Classes lists every asset class.
func Classes() []string {
	return []string{Crypto, Stocks, Commodities, Forex}
}

// Base returns the asset part of a market symbol, such as BTC for BTC-PERP or AAPLx for AAPLx/USDC.
func Base(symbol string) string {
	if i := strings.IndexAny(symbol, "-/"); i >= 0 {
		return symbol[:i]
	}
	return symbol
}

// Of returns the asset class of a market from the venue's own class name, or from its symbol when the venue names none or one this package does not know.
func Of(symbol, venueClass string) string {
	if class, ok := venueClasses[strings.ToLower(strings.TrimSpace(venueClass))]; ok {
		return class
	}
	base := Base(symbol)
	upper := strings.ToUpper(base)
	switch {
	case gold[upper]:
		return Commodities
	case currencies[upper], dollarPair(upper):
		return Forex
	case stockToken.MatchString(base):
		return Stocks
	}
	return Crypto
}

// dollarPair reports whether a base is a currency pair against the dollar, such as EURUSD or USDJPY.
func dollarPair(upper string) bool {
	if len(upper) != 6 {
		return false
	}
	return (strings.HasSuffix(upper, "USD") && currencies[upper[:3]]) || (strings.HasPrefix(upper, "USD") && currencies[upper[3:]])
}
