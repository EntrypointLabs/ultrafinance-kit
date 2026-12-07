package filestore

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"syscall"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// These are the default time limit and redirect limit when fetching remote images.
const (
	defaultRehostTimeout      = 10 * time.Second
	defaultRehostMaxRedirects = 3
)

// disallowedPrefixes lists special network address ranges that remote images must never be fetched from.
var disallowedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// RehostConfig sets the storage folder, size, time and redirect limits for copying remote images.
type RehostConfig struct {
	Prefix       string
	MaxBytes     int64
	Timeout      time.Duration
	MaxRedirects int
}

// ImageRehoster downloads images from public web links and saves copies in our own storage.
type ImageRehoster struct {
	uploader *UploadedImageUploader
	client   *http.Client
	cfg      RehostConfig
	blocked  func(netip.Addr) bool
}

// NewImageRehoster sets up a downloader that only reaches safe public addresses.
func NewImageRehoster(uploader *UploadedImageUploader, httpClient *http.Client, cfg RehostConfig) (*ImageRehoster, error) {
	if uploader == nil {
		return nil, NewValidationError("uploader", "is required")
	}
	if cfg.MaxBytes < 0 || cfg.Timeout < 0 || cfg.MaxRedirects < 0 {
		return nil, NewValidationError("rehost config", "limits must not be negative")
	}
	if cfg.MaxBytes == 0 || cfg.MaxBytes > uploader.cfg.MaxBytes {
		cfg.MaxBytes = uploader.cfg.MaxBytes
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultRehostTimeout
	}
	if cfg.MaxRedirects == 0 {
		cfg.MaxRedirects = defaultRehostMaxRedirects
	}

	var client http.Client
	if httpClient != nil {
		client = *httpClient
	}
	base := client.Transport
	if base == nil {
		base = pqtls.Transport()
	}
	baseTransport, ok := base.(*http.Transport)
	if !ok {
		return nil, NewValidationError("http client", "transport must be an *http.Transport")
	}

	r := &ImageRehoster{uploader: uploader, cfg: cfg, blocked: isDisallowedIP}
	transport := baseTransport.Clone()
	transport.Proxy = nil
	transport.DialTLSContext = nil
	transport.DialContext = (&net.Dialer{Timeout: cfg.Timeout, Control: r.checkDial}).DialContext
	client.Transport = transport
	client.Timeout = cfg.Timeout
	client.Jar = nil
	client.CheckRedirect = r.checkRedirect
	r.client = &client
	return r, nil
}

// Rehost downloads an image from a web link, saves a copy and returns the new public link.
func (r *ImageRehoster) Rehost(ctx context.Context, sourceURL string) (string, error) {
	u, err := url.Parse(sourceURL)
	if err != nil {
		return "", NewValidationError("url", "is not a valid URL")
	}
	if err := r.checkURL(u); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("filestore: build rehost request: %w", err)
	}
	req.Header.Set("Accept", "image/*")
	resp, err := r.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("filestore: fetch image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("filestore: fetch image: unexpected status %d", resp.StatusCode)
	}
	if resp.ContentLength > r.cfg.MaxBytes {
		return "", NewValidationError("image", "exceeds the maximum size")
	}
	data, err := readLimited(resp.Body, r.cfg.MaxBytes)
	if err != nil {
		return "", err
	}
	return r.uploader.Upload(ctx, r.cfg.Prefix, bytes.NewReader(data))
}

// checkRedirect stops after too many redirects and checks each new link is safe.
func (r *ImageRehoster) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > r.cfg.MaxRedirects {
		return NewValidationError("url", "too many redirects")
	}
	return r.checkURL(req.URL)
}

// checkURL requires an https link with a host, no login details and no blocked address.
func (r *ImageRehoster) checkURL(u *url.URL) error {
	if u.Scheme != "https" {
		return NewValidationError("url", "must use https")
	}
	if u.Hostname() == "" || u.User != nil {
		return NewValidationError("url", "must have a host and no user info")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && r.blocked(ip) {
		return NewValidationError("url", "points to a disallowed address")
	}
	return nil
}

// checkDial blocks the connection if the address it actually connects to is not allowed.
func (r *ImageRehoster) checkDial(network, address string, _ syscall.RawConn) error {
	if network != "tcp4" && network != "tcp6" {
		return NewValidationError("url", "unsupported network")
	}
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || r.blocked(addrPort.Addr()) {
		return NewValidationError("url", "resolves to a disallowed address")
	}
	return nil
}

// isDisallowedIP reports whether an address is private, local or otherwise not a normal public address.
func isDisallowedIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return true
	}
	return slices.ContainsFunc(disallowedPrefixes, func(p netip.Prefix) bool { return p.Contains(addr) })
}
