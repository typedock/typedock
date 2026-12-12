package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	ErrInvalidURL   = errors.New("invalid URL")
	ErrDisallowedIP = errors.New("URL resolves to a private or reserved address")
)

var extraBlockedCIDRs []*net.IPNet

func init() {
	cidrs := []string{
		"0.0.0.0/8",          // Current network (RFC 1122)
		"100.64.0.0/10",      // Shared Address Space / CGNAT (RFC 6598)
		"169.254.0.0/16",     // Link-local / Cloud IMDS (RFC 3927)
		"192.0.0.0/24",       // IETF Protocol Assignments / Oracle Cloud IMDS
		"192.0.2.0/24",       // TEST-NET-1
		"198.18.0.0/15",      // Benchmarking (RFC 2544)
		"198.51.100.0/24",    // TEST-NET-2
		"203.0.113.0/24",     // TEST-NET-3
		"224.0.0.0/4",        // Multicast
		"240.0.0.0/4",        // Reserved (RFC 1112)
		"255.255.255.255/32", // Limited Broadcast
		"::/96",              // Deprecated IPv4-compatible IPv6 (e.g. ::127.0.0.1)
		"64:ff9b::/96",       // NAT64 well-known prefix (RFC 6052)
		"64:ff9b:1::/48",     // NAT64 local-use prefix (RFC 8215)
		"100::/64",           // Discard-Only (RFC 6666)
		"2001::/32",          // Teredo tunneling (RFC 4380)
		"2001:db8::/32",      // Documentation
		"2002::/16",          // 6to4 (RFC 3056)
	}
	for _, c := range cidrs {
		_, ipNet, err := net.ParseCIDR(c)
		if err == nil {
			extraBlockedCIDRs = append(extraBlockedCIDRs, ipNet)
		}
	}
}

// ValidateExternalURL enforces SSRF protections: only http/https schemes and non-private IPs.
func ValidateExternalURL(rawURL string) (*url.URL, error) {
	return ValidateExternalURLContext(context.Background(), rawURL)
}

// ValidateExternalURLContext enforces SSRF protections while honoring ctx cancellation/deadlines
// during DNS resolution (still capped at 3 seconds).
func ValidateExternalURLContext(ctx context.Context, rawURL string) (*url.URL, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing hostname", ErrInvalidURL)
	}
	// Strip trailing FQDN dot(s) so "localhost." cannot evade hostname checks
	lowerHost := strings.TrimRight(strings.ToLower(host), ".")
	if lowerHost == "" || lowerHost == "localhost" ||
		strings.HasSuffix(lowerHost, ".localhost") ||
		strings.HasSuffix(lowerHost, ".local") ||
		strings.HasSuffix(lowerHost, ".internal") ||
		strings.HasSuffix(lowerHost, ".arpa") {
		return nil, ErrDisallowedIP
	}

	if ip := net.ParseIP(host); ip != nil {
		if IsPrivateOrReservedIP(ip) {
			return nil, ErrDisallowedIP
		}
		return u, nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil || len(ips) == 0 {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
		}
		return nil, fmt.Errorf("%w: failed to resolve host", ErrInvalidURL)
	}
	for _, ipAddr := range ips {
		if IsPrivateOrReservedIP(ipAddr.IP) {
			return nil, ErrDisallowedIP
		}
	}
	return u, nil
}

// IsPrivateOrReservedIP returns true if ip is loopback, private, link-local, metadata,
// CGNAT, NAT64/6to4/Teredo/IPv4-compatible, broadcast, or otherwise non-public.
func IsPrivateOrReservedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, ipNet := range extraBlockedCIDRs {
		if ipNet.Contains(ip) {
			return true
		}
	}
	return false
}

func isPrivateOrReservedIP(ip net.IP) bool {
	return IsPrivateOrReservedIP(ip)
}

// ValidateExternalHostContext resolves host (IP or domain) and verifies none of its IPs are private/reserved.
func ValidateExternalHostContext(ctx context.Context, host string) (net.IP, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h := strings.TrimSpace(host)
	if h == "" {
		return nil, fmt.Errorf("%w: missing hostname", ErrInvalidURL)
	}
	lowerHost := strings.TrimRight(strings.ToLower(h), ".")
	if lowerHost == "" || lowerHost == "localhost" ||
		strings.HasSuffix(lowerHost, ".localhost") ||
		strings.HasSuffix(lowerHost, ".local") ||
		strings.HasSuffix(lowerHost, ".internal") {
		return nil, ErrDisallowedIP
	}
	if ip := net.ParseIP(h); ip != nil {
		if IsPrivateOrReservedIP(ip) {
			return nil, ErrDisallowedIP
		}
		return ip, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(lookupCtx, h)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("%w: cannot resolve %s", ErrInvalidURL, h)
	}
	for _, ipAddr := range ips {
		if IsPrivateOrReservedIP(ipAddr.IP) {
			return nil, ErrDisallowedIP
		}
	}
	return ips[0].IP, nil
}

// NewSafeHTTPClient returns an http.Client with SSRF dial-time protection and strict redirect validation.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		Proxy: nil, // Never route SSRF-guarded traffic through unvalidated environment proxies
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ip, err := ValidateExternalHostContext(ctx, host)
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			// Prevent HTTPS -> HTTP downgrade on redirect
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("refusing HTTPS to HTTP redirect downgrade")
			}
			if _, err := ValidateExternalURLContext(req.Context(), req.URL.String()); err != nil {
				return err
			}
			// Strip sensitive authentication headers when redirecting across origins
			if len(via) > 0 && !sameOriginURL(via[len(via)-1].URL, req.URL) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("X-API-Key")
				req.Header.Del("Api-Key")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}
