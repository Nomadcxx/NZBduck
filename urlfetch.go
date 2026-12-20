package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"
)

var (
	errBlockedURL            = errors.New("URL destination is blocked (private or non-global address requires allow_private_urls)")
	errURLScheme             = errors.New("URL must use http or https")
	errURLDowngrade          = errors.New("refusing HTTPS to HTTP redirect downgrade")
	urlFetchTimeout          = 30 * time.Second
	urlResponseHeaderTimeout = 15 * time.Second
	urlLookupIPAddr          = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
	reservedRanges = mustPrefixes(
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.168.0.0/16",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"224.0.0.0/4",
		"240.0.0.0/4",
		"::/128",
		"::1/128",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
		"100::/64",
		"2001::/32",
		"2001:2::/48",
		"2001:10::/28",
		"2001:20::/28",
		"2001:db8::/32",
		"2002::/16",
		"fc00::/7",
		"fe80::/10",
		"fec0::/10",
		"ff00::/8",
	)
)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

type privateAllowlist struct {
	prefixes []netip.Prefix
	hosts    []string
}

func parsePrivateAllowlist(entries []string) privateAllowlist {
	var al privateAllowlist
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			al.prefixes = append(al.prefixes, p)
			continue
		}
		if addr, err := netip.ParseAddr(s); err == nil {
			addr = addr.Unmap()
			al.prefixes = append(al.prefixes, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		al.hosts = append(al.hosts, strings.ToLower(s))
	}
	return al
}

func (al privateAllowlist) allowed(addr netip.Addr, host string) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	for _, p := range al.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, allowedHost := range al.hosts {
		if h == strings.TrimSuffix(allowedHost, ".") {
			return true
		}
	}
	if !addr.IsGlobalUnicast() {
		return false
	}
	for _, blocked := range reservedRanges {
		if blocked.Contains(addr) {
			return false
		}
	}
	return true
}

func checkURLRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if !strings.EqualFold(req.URL.Scheme, "http") && !strings.EqualFold(req.URL.Scheme, "https") {
		return errURLScheme
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") {
		return errURLDowngrade
	}
	return nil
}

// safeDialContext resolves hostnames and enforces SSRF checks against
// allow_private_urls on every connection attempt.
func safeDialContext(allowPrivate []string, dialTimeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	al := parsePrivateAllowlist(allowPrivate)
	dialer := &net.Dialer{Timeout: dialTimeout}
	return func(dctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := urlLookupIPAddr(dctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("host resolved to no addresses")
		}
		var checked []netip.Addr
		for _, ipAddr := range ips {
			addr, ok := netip.AddrFromSlice(ipAddr.IP)
			if ok && ipAddr.Zone != "" {
				addr = addr.WithZone(ipAddr.Zone)
			}
			if !ok || !al.allowed(addr, host) {
				return nil, errBlockedURL
			}
			checked = append(checked, addr.Unmap())
		}
		var lastErr error
		for _, addr := range checked {
			conn, err := dialer.DialContext(dctx, network, net.JoinHostPort(addr.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func newSafeTransport(allowPrivate []string, headerTimeout time.Duration, disableCompression bool) *http.Transport {
	return &http.Transport{
		Proxy:                 nil, // Never bypass DialContext SSRF checks via env proxies.
		DisableCompression:    disableCompression,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		DialContext:           safeDialContext(allowPrivate, 10*time.Second),
	}
}

func newSafeHTTPClient(allowPrivate []string, timeout time.Duration) (*http.Client, func()) {
	transport := newSafeTransport(allowPrivate, min(timeout, urlResponseHeaderTimeout), false)
	client := &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: checkURLRedirect,
	}
	return client, transport.CloseIdleConnections
}

// fetchNZBURL downloads an NZB over HTTP(S) with SSRF checks on every dial and
// redirect, bounded timeout, and bounded decoded size (maxNZBSize).
// errURLTooLarge reports a response beyond the caller's limit.
var errURLTooLarge = errors.New("URL response too large")

func fetchNZBURL(ctx context.Context, rawURL string, allowPrivate []string) (string, []byte, error) {
	name, data, err := fetchURL(ctx, rawURL, allowPrivate, maxNZBSize)
	if errors.Is(err, errURLTooLarge) {
		return "", nil, errNZBSize
	}
	return name, data, err
}

// fetchURL downloads at most limit bytes from an http(s) URL through the
// SSRF-safe transport and names the file the server suggests.
func fetchURL(ctx context.Context, rawURL string, allowPrivate []string, limit int64) (string, []byte, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", nil, errors.New("invalid URL")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", nil, errURLScheme
	}
	transport := newSafeTransport(allowPrivate, urlResponseHeaderTimeout, true)
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport:     transport,
		Timeout:       urlFetchTimeout,
		CheckRedirect: checkURLRedirect,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", nil, errors.New("invalid URL request")
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("User-Agent", "NZBduck/1.0")

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errBlockedURL) {
			return "", nil, errBlockedURL
		}
		if errors.Is(err, errURLScheme) {
			return "", nil, errURLScheme
		}
		if errors.Is(err, errURLDowngrade) {
			return "", nil, errURLDowngrade
		}
		// Never leak URL query parameters or embedded auth tokens in error messages.
		return "", nil, fmt.Errorf("fetch URL failed: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, fmt.Errorf("URL returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return "", nil, errURLTooLarge
	}

	var reader io.Reader = io.LimitReader(resp.Body, limit+1)
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return "", nil, errors.New("invalid gzip response")
		}
		defer gz.Close()
		reader = io.LimitReader(gz, limit+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", nil, errors.New("failed reading URL response")
	}
	if int64(len(data)) > limit {
		return "", nil, errURLTooLarge
	}
	name := extractURLFilename(resp)
	return name, data, nil
}

func unwrapURLError(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok && ue.Err != nil {
		return ue.Err
	}
	return err
}

func extractURLFilename(resp *http.Response) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := strings.TrimSpace(params["filename"]); fn != "" {
				base := filepath.Base(strings.ReplaceAll(fn, "\\", "/"))
				if base != "" && base != "." && base != "/" {
					return base
				}
			}
		}
	}
	if resp.Request != nil && resp.Request.URL != nil {
		base := path.Base(resp.Request.URL.Path)
		if base != "" && base != "." && base != "/" {
			return base
		}
	}
	return "download.nzb"
}
