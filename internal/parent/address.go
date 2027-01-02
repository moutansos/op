package parent

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

var errPublicHTTP = errors.New("refusing to send the credential over plain HTTP to a public address; use https")

// carrierNAT is used by Tailscale and similar private networks.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

func privateAddress(address netip.Addr) bool {
	address = address.Unmap()
	return address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || carrierNAT.Contains(address)
}

// ValidateURL checks a configured parent base URL without resolving names.
func ValidateURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("must be an http or https URL without credentials, query, or fragment")
	}
	if parsed.Scheme == "http" {
		if address, err := netip.ParseAddr(parsed.Hostname()); err == nil && !privateAddress(address) {
			return errors.New("must use https for a public address")
		}
	}
	return nil
}

func connectURL(raw string) (string, error) {
	if err := ValidateURL(raw); err != nil {
		return "", fmt.Errorf("parent URL %w", err)
	}
	// String lowercases the scheme, which dialClient relies on.
	parsed, err := url.Parse(strings.TrimRight(raw, "/") + ConnectPath)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// dialClient makes the WebSocket handshake. Over plain HTTP it checks the
// address actually being connected to, so a name cannot resolve to a public
// one, and it skips any configured proxy, which would see the credential.
func dialClient(target string) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
	}
	if strings.HasPrefix(target, "http:") {
		transport.Proxy = nil
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			parsed, err := netip.ParseAddrPort(address)
			if err != nil || !privateAddress(parsed.Addr()) {
				return errPublicHTTP
			}
			return nil
		}
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
