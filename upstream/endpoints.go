package upstream

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

var (
	ErrInvalidURL  = errors.New("upstream: invalid url")
	ErrNoEndpoints = errors.New("upstream: no endpoints configured")
)

// Endpoints holds the main upstream address and the backups to try if it fails.
type Endpoints struct {
	Primary   string
	Fallbacks []string
}

// NewEndpoints cleans up and checks the addresses, drops blanks and repeats, and picks the first as main.
func NewEndpoints(primary string, defaults ...string) (Endpoints, error) {
	urls, err := normalize(append([]string{primary}, defaults...))
	if err != nil {
		return Endpoints{}, err
	}
	canon := make([]string, len(urls))
	for i, u := range urls {
		canon[i] = u.String()
	}
	return Endpoints{Primary: canon[0], Fallbacks: canon[1:]}, nil
}

// all returns the main address followed by the backups.
func (e Endpoints) all() []string {
	return append([]string{e.Primary}, e.Fallbacks...)
}

// normalize checks each address and returns the unique ones in order.
func normalize(raws []string) ([]*url.URL, error) {
	var urls []*url.URL
	for _, raw := range raws {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := parseEndpoint(raw)
		if err != nil {
			return nil, err
		}
		duplicate := slices.ContainsFunc(urls, func(seen *url.URL) bool {
			return seen.String() == u.String()
		})
		if !duplicate {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return nil, ErrNoEndpoints
	}
	return urls, nil
}

// parseEndpoint checks one address and returns it in a standard form.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: unparseable", ErrInvalidURL)
	}
	query, err := url.ParseQuery(u.RawQuery)
	switch {
	case !u.IsAbs() || u.Host == "":
		return nil, fmt.Errorf("%w: not absolute", ErrInvalidURL)
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("%w: scheme must be http or https", ErrInvalidURL)
	case u.User != nil:
		return nil, fmt.Errorf("%w: userinfo not allowed", ErrInvalidURL)
	case u.Fragment != "":
		return nil, fmt.Errorf("%w: fragment not allowed", ErrInvalidURL)
	case err != nil:
		return nil, fmt.Errorf("%w: malformed query", ErrInvalidURL)
	}
	return &url.URL{
		Scheme:   u.Scheme,
		Host:     strings.ToLower(u.Host),
		Path:     strings.TrimSuffix(u.Path, "/"),
		RawQuery: query.Encode(),
	}, nil
}

// redact returns just the scheme and host of an address so secrets in the path or query are hidden.
func redact(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}
