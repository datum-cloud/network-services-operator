// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefuseNonPublicAddress(t *testing.T) {
	refused := []string{
		"127.0.0.1:80",
		"10.1.2.3:443",
		"172.16.0.1:80",
		"192.168.1.1:80",
		"100.64.0.1:80",
		"169.254.169.254:80",
		"0.0.0.0:80",
		"[::1]:80",
		"[fe80::1%eth0]:80",
		"[fd00::1]:80",
		"[::ffff:127.0.0.1]:80",
		"[::ffff:169.254.169.254]:80",
		"[64:ff9b::a9fe:a9fe]:80",
		"[64:ff9b:1::1]:80",
	}
	for _, addr := range refused {
		t.Run(addr, func(t *testing.T) {
			err := refuseNonPublicAddress("tcp", addr, nil)
			_, ok := asNonPublicAddress(err)
			assert.True(t, ok, "expected %s to be refused, got %v", addr, err)
		})
	}

	allowed := []string{
		"8.8.8.8:80",
		"1.1.1.1:443",
		"[2606:4700:4700::1111]:443",
		"[64:ff9b::808:808]:80",
	}
	for _, addr := range allowed {
		t.Run(addr, func(t *testing.T) {
			assert.NoError(t, refuseNonPublicAddress("tcp", addr, nil))
		})
	}
}

func TestDefaultHTTPGetRefusesLoopback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	body, resp, err := defaultHTTPGet(context.Background(), srv.URL)
	require.Error(t, err)
	_, ok := asNonPublicAddress(err)
	assert.True(t, ok, "expected a non-public address error, got %v", err)
	assert.Nil(t, body)
	assert.Nil(t, resp)
	assert.Zero(t, hits.Load())
}

func TestVerificationClientChecksEveryRedirect(t *testing.T) {
	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		_, _ = w.Write([]byte("secret"))
	}))
	defer internal.Close()

	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL, http.StatusFound)
	}))
	defer public.Close()

	internalAddr := internal.Listener.Addr().String()
	c := newVerificationHTTPClient(func(network, address string, rc syscall.RawConn) error {
		if address == internalAddr {
			return refuseNonPublicAddress(network, address, rc)
		}
		return nil
	})

	_, _, err := verificationGet(context.Background(), c, public.URL)
	require.Error(t, err)
	_, ok := asNonPublicAddress(err)
	assert.True(t, ok, "expected a non-public address error, got %v", err)
	assert.Zero(t, internalHits.Load())
}

func TestVerificationClientStopsRedirectLoops(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("%s/next", srv.URL), http.StatusFound)
	}))
	defer srv.Close()

	c := newVerificationHTTPClient(func(string, string, syscall.RawConn) error { return nil })
	_, _, err := verificationGet(context.Background(), c, srv.URL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirects")
}

func TestVerificationClientRedirectLimit(t *testing.T) {
	tests := []struct {
		hops    int
		wantErr bool
	}{
		{hops: verificationMaxRedirects, wantErr: false},
		{hops: verificationMaxRedirects + 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.hops), func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n, _ := strconv.Atoi(r.URL.Query().Get("n"))
				if n < tt.hops {
					http.Redirect(w, r, fmt.Sprintf("%s/?n=%d", srv.URL, n+1), http.StatusFound)
					return
				}
				_, _ = w.Write([]byte("token"))
			}))
			defer srv.Close()

			c := newVerificationHTTPClient(func(string, string, syscall.RawConn) error { return nil })
			body, _, err := verificationGet(context.Background(), c, srv.URL+"/?n=0")
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "redirects")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "token", string(body))
		})
	}
}
