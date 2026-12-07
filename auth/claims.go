package auth

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// These limits and claim names control how token lists are read and checked.
const (
	maxListItems   = 64
	maxItemLen     = 128
	maxSubjectLen  = 256
	scopeClaim     = "scope"
	rolesClaim     = "roles"
	walletsClaim   = "wallets"
	scopeSeparator = " "
)

// Kind says whether a caller is a person or another backend service.
type Kind int

// Unknown, User and Service are the possible kinds of caller.
const (
	Unknown Kind = iota
	User
	Service
)

// String returns the kind as a lowercase word such as user or service.
func (k Kind) String() string {
	switch k {
	case User:
		return "user"
	case Service:
		return "service"
	default:
		return "unknown"
	}
}

// UnmarshalText reads a kind from text like user or service and fails on anything else.
func (k *Kind) UnmarshalText(text []byte) error {
	switch strings.ToLower(string(text)) {
	case "user":
		*k = User
	case "service":
		*k = Service
	default:
		return fmt.Errorf("auth: unknown principal kind %q", text)
	}
	return nil
}

// Claims holds the checked facts about who sent a request and what they may do.
type Claims struct {
	Subject  string
	Issuer   string
	Audience []string
	Kind     Kind
	Scopes   []string
	Roles    []string
	Wallets  []string

	trustAllAccounts bool
}

// HasScope reports whether the caller was granted the named permission scope.
func (c *Claims) HasScope(s string) bool {
	return s != "" && slices.Contains(c.Scopes, s)
}

// HasRole reports whether a user caller has the named role.
func (c *Claims) HasRole(r string) bool {
	return r != "" && c.Kind == User && slices.Contains(c.Roles, r)
}

// CanActOn reports whether the caller may act on the given wallet account.
func (c *Claims) CanActOn(account string) bool {
	if account == "" {
		return false
	}
	switch c.Kind {
	case User:
		return slices.ContainsFunc(c.Wallets, func(w string) bool { return sameAccount(w, account) })
	case Service:
		return c.trustAllAccounts
	default:
		return false
	}
}

// sameAccount reports whether two wallet addresses are the same, ignoring letter case for Ethereum addresses.
func sameAccount(a, b string) bool {
	if a == b {
		return true
	}
	return isEVMAddress(a) && isEVMAddress(b) && strings.EqualFold(a, b)
}

// isEVMAddress reports whether the text looks like an Ethereum style 0x address.
func isEVMAddress(s string) bool {
	if len(s) != 42 || !strings.HasPrefix(s, "0x") {
		return false
	}
	_, err := hex.DecodeString(s[2:])
	return err == nil
}

// validSubject reports whether a user id is present, not too long and valid text.
func validSubject(s string) bool {
	return s != "" && len(s) <= maxSubjectLen && utf8.ValidString(s)
}

// validList reports whether a list is short enough and every item is non-empty, not too long and has no spaces.
func validList(items []string) bool {
	if len(items) > maxListItems {
		return false
	}
	for _, item := range items {
		if item == "" || len(item) > maxItemLen || !utf8.ValidString(item) || strings.ContainsFunc(item, unicode.IsSpace) {
			return false
		}
	}
	return true
}
