// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"go.datum.net/network-services-operator/internal/util/addressrange"
)

const (
	verificationTimeout      = 10 * time.Second
	verificationMaxRedirects = 5
)

type nonPublicAddressError struct {
	addr netip.Addr
	r    addressrange.Range
}

func (e *nonPublicAddressError) Error() string {
	return fmt.Sprintf("%s is in the %s range %s", e.addr, e.r.Name, e.r.Prefix)
}

func refuseNonPublicAddress(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("parsing dial address %q: %w", address, err)
	}
	addr := ap.Addr().WithZone("")
	if r, ok := addressrange.RefusedAtEdge(addr); ok {
		return &nonPublicAddressError{addr: addr, r: r}
	}
	if addr.Is4In6() {
		if r, ok := addressrange.RefusedAtEdge(addr.Unmap()); ok {
			return &nonPublicAddressError{addr: addr, r: r}
		}
	}
	return nil
}

func newVerificationHTTPClient(control func(network, address string, c syscall.RawConn) error) *http.Client {
	dialer := &net.Dialer{
		Timeout: verificationTimeout,
		Control: control,
	}
	return &http.Client{
		Timeout: verificationTimeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: verificationTimeout,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= verificationMaxRedirects {
				return fmt.Errorf("stopped after %d redirects", verificationMaxRedirects)
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

var verificationHTTPClient = newVerificationHTTPClient(refuseNonPublicAddress)

func asNonPublicAddress(err error) (*nonPublicAddressError, bool) {
	var e *nonPublicAddressError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

func verificationGet(ctx context.Context, c *http.Client, url string) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("creating request: %w", err)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("executing request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, resp, nil
	}

	body, err := readVerificationBody(resp)
	if err != nil {
		return nil, resp, fmt.Errorf("reading response body: %w", err)
	}
	return body, resp, nil
}
