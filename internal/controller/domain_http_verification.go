// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"go.datum.net/network-services-operator/internal/validation"
)

const (
	httpVerificationTimeout   = 10 * time.Second
	httpVerificationBodyLimit = 1024
)

var errVerificationAddressNotPublic = errors.New("verification address is not public")

func refuseNonPublicAddress(address netip.AddrPort) error {
	if r, ok := validation.NonPublicAddressRange(address.Addr().String()); ok {
		return fmt.Errorf("%w: %s is in the %s range %s", errVerificationAddressNotPublic, address, r.Name, r.Prefix)
	}
	return nil
}

func newPublicHTTPVerificationGet() func(ctx context.Context, url string) ([]byte, *http.Response, error) {
	return newHTTPVerificationGet(refuseNonPublicAddress)
}

func newHTTPVerificationGet(
	refuse func(netip.AddrPort) error,
) func(ctx context.Context, url string) ([]byte, *http.Response, error) {
	dialer := &net.Dialer{
		Timeout: httpVerificationTimeout,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("%w: cannot parse %q", errVerificationAddressNotPublic, address)
			}
			return refuse(addrPort)
		},
	}
	client := &http.Client{
		Timeout: httpVerificationTimeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: httpVerificationTimeout,
			DisableKeepAlives:   true,
		},
	}

	return func(ctx context.Context, url string) ([]byte, *http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("creating request: %w", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("executing request: %w", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, resp, nil
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, httpVerificationBodyLimit))
		if err != nil {
			return nil, resp, fmt.Errorf("reading response body: %w", err)
		}

		return body, resp, nil
	}
}
