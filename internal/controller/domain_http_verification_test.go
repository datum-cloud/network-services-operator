// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

func TestRefuseNonPublicAddress(t *testing.T) {
	t.Parallel()

	refused := []string{
		"127.0.0.1:80",
		"10.0.0.1:80",
		"172.16.0.1:80",
		"192.168.1.1:80",
		"100.64.0.1:80",
		"169.254.169.254:80",
		"0.0.0.0:80",
		"0.1.2.3:80",
		"[::1]:80",
		"[::]:80",
		"[fc00::1]:443",
		"[fd12:3456::1]:443",
		"[fe80::1]:80",
		"[fe80::1%en0]:80",
		"[::ffff:127.0.0.1]:80",
		"[::ffff:10.0.0.1]:80",
		"[::ffff:169.254.169.254]:80",
		"[64:ff9b::a00:1]:80",
	}
	for _, address := range refused {
		t.Run(address, func(t *testing.T) {
			t.Parallel()
			assert.ErrorIs(t, refuseNonPublicAddress(netip.MustParseAddrPort(address)), errVerificationAddressNotPublic)
		})
	}

	allowed := []string{
		"8.8.8.8:80",
		"1.1.1.1:443",
		"[2001:4860:4860::8888]:443",
		"[::ffff:8.8.8.8]:80",
	}
	for _, address := range allowed {
		t.Run(address, func(t *testing.T) {
			t.Parallel()
			assert.NoError(t, refuseNonPublicAddress(netip.MustParseAddrPort(address)))
		})
	}
}

type countingServer struct {
	*httptest.Server
	conns atomic.Int32
}

func newCountingServer(t *testing.T, handler http.Handler) *countingServer {
	t.Helper()
	s := &countingServer{Server: httptest.NewUnstartedServer(handler)}
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.conns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	return s
}

func (s *countingServer) addrPort(t *testing.T) netip.AddrPort {
	t.Helper()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	ap, err := netip.ParseAddrPort(u.Host)
	require.NoError(t, err)
	return ap
}

func (s *countingServer) port(t *testing.T) uint16 {
	return s.addrPort(t).Port()
}

func TestHTTPVerificationGet(t *testing.T) {
	t.Parallel()

	internal := newCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "internal-secret")
	}))

	public := newCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_, _ = fmt.Fprint(w, "verification-token")
		case "/to-internal":
			http.Redirect(w, r, internal.URL+"/", http.StatusFound)
		case "/to-internal-name":
			http.Redirect(w, r, fmt.Sprintf("http://localhost:%d/", internal.port(t)), http.StatusFound)
		case "/to-public":
			http.Redirect(w, r, "/token", http.StatusMovedPermanently)
		default:
			http.NotFound(w, r)
		}
	}))
	publicAddr := public.addrPort(t)

	httpGet := newHTTPVerificationGet(func(address netip.AddrPort) error {
		if address == publicAddr {
			return nil
		}
		return refuseNonPublicAddress(address)
	})

	refusedCases := []struct {
		name string
		url  string
	}{
		{name: "internal address", url: internal.URL + "/"},
		{name: "internal name", url: fmt.Sprintf("http://localhost:%d/", internal.port(t))},
		{name: "IPv4-mapped IPv6 internal address", url: fmt.Sprintf("http://[::ffff:127.0.0.1]:%d/", internal.port(t))},
		{name: "public URL redirecting to an internal address", url: public.URL + "/to-internal"},
		{name: "public URL redirecting to an internal name", url: public.URL + "/to-internal-name"},
	}
	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			body, resp, err := httpGet(context.Background(), tc.url)
			assert.ErrorIs(t, err, errVerificationAddressNotPublic)
			assert.Nil(t, body)
			assert.Nil(t, resp)
		})
	}
	assert.Zero(t, internal.conns.Load(), "the guard must refuse before any connection reaches the internal server")

	t.Run("production guard refuses the server the test guard allows", func(t *testing.T) {
		before := public.conns.Load()
		_, _, err := newPublicHTTPVerificationGet()(context.Background(), public.URL+"/token")
		assert.ErrorIs(t, err, errVerificationAddressNotPublic)
		assert.Equal(t, before, public.conns.Load())
	})

	t.Run("public URL", func(t *testing.T) {
		body, resp, err := httpGet(context.Background(), public.URL+"/token")
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "verification-token", string(body))
	})

	t.Run("public URL redirecting to a public URL", func(t *testing.T) {
		body, resp, err := httpGet(context.Background(), public.URL+"/to-public")
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "verification-token", string(body))
	})
}

func TestAttemptHTTPVerificationStatus(t *testing.T) {
	t.Parallel()

	const token = "8b0e4c0e-5d6a-4f0b-9c39-2a1f7f3c6d11"

	internal := newCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "internal-secret")
	}))

	tests := []struct {
		name          string
		url           string
		httpGet       func(ctx context.Context, url string) ([]byte, *http.Response, error)
		wantReason    string
		wantMessage   string
		forbiddenText []string
	}{
		{
			name:          "non-public address",
			url:           fmt.Sprintf("http://localhost:%d/", internal.port(t)),
			httpGet:       newPublicHTTPVerificationGet(),
			wantReason:    networkingv1alpha.DomainReasonAddressNotPublic,
			forbiddenText: []string{"127.0.0.1", "::1", "localhost", "loopback", "internal-secret"},
		},
		{
			name: "body without the token",
			url:  "http://example.com/",
			httpGet: func(context.Context, string) ([]byte, *http.Response, error) {
				return []byte("internal-secret"), &http.Response{StatusCode: http.StatusOK}, nil
			},
			wantReason:    networkingv1alpha.DomainReasonVerificationRecordContentMismatch,
			wantMessage:   fmt.Sprintf("HTTP token content mismatch. Expected the response body to be %q.", token),
			forbiddenText: []string{"internal-secret"},
		},
		{
			name: "body wrapping the token",
			url:  "http://example.com/",
			httpGet: func(context.Context, string) ([]byte, *http.Response, error) {
				return []byte("<html>" + token + " internal-secret</html>"), &http.Response{StatusCode: http.StatusOK}, nil
			},
			wantReason: networkingv1alpha.DomainReasonVerificationRecordContentMismatch,
			wantMessage: fmt.Sprintf(
				"HTTP token content mismatch. The response body contains %q with other content around it; serve only the token.", token),
			forbiddenText: []string{"internal-secret", "<html>"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &DomainReconciler{httpGet: tt.httpGet}
			status := &networkingv1alpha.DomainStatus{
				Verification: &networkingv1alpha.DomainVerificationStatus{
					HTTPToken: networkingv1alpha.HTTPVerificationToken{URL: tt.url, Body: token},
				},
			}
			condition := &metav1.Condition{Type: networkingv1alpha.DomainConditionVerifiedHTTP, Status: metav1.ConditionFalse}

			r.attemptHTTPVerification(context.Background(), status, condition)

			assert.Equal(t, metav1.ConditionFalse, condition.Status)
			assert.Equal(t, tt.wantReason, condition.Reason)
			if tt.wantMessage != "" {
				assert.Equal(t, tt.wantMessage, condition.Message)
			}
			for _, text := range tt.forbiddenText {
				assert.NotContains(t, condition.Message, text)
			}
		})
	}
	assert.Zero(t, internal.conns.Load())
}
