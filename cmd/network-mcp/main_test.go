// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"go.datum.net/network-services-operator/internal/mcpserver"
)

func TestTheProjectComesFromTheHeader(t *testing.T) {
	base := &rest.Config{Host: "https://api.datum.net"}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer abc")
	r.Header.Set(mcpserver.ProjectHeader, "from-the-header")

	deps, err := depsFromRequest(r, base)(context.Background())
	require.NoError(t, err)
	assert.NotNil(t, deps.Reader)
	assert.Equal(t, "default", deps.Namespace)
}

func TestAToolCallWithoutCredentialsFails(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	_, err := depsFromRequest(r, &rest.Config{Host: "https://api.datum.net"})(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not forward the user's identity")
}

func TestEveryURLTheCapabilityDocumentPromisesIsServed(t *testing.T) {
	h, err := newKnowledgeHandler()
	require.NoError(t, err)

	paths := h.Paths()
	for _, want := range []string{
		mcpserver.KnowledgePath,
		"/runbooks/network-create.md",
		"/runbooks/network-service-create.md",
		"/runbooks/network-not-ready.md",
		"/runbooks/network-location-triage.md",
		"/runbooks/network-interface-triage.md",
		"/runbooks/network-service-not-serving.md",
		"/runbooks/network-deletion-stuck.md",
	} {
		assert.Contains(t, paths, want)
	}
	for _, p := range paths {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		assert.Equal(t, http.StatusOK, w.Code, p)
		assert.NotEmpty(t, w.Body.String(), p)
	}
}

// TestTheControlPlaneSeesWhichServerCalled pins the header the platform names
// the client behind every API call from: this server, at the version it was
// built as, and never the plugin whose code it shares.
func TestTheControlPlaneSeesWhichServerCalled(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("User-Agent"))
		mu.Unlock()
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// seen returns the user agents received since it was last called.
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}

	t.Cleanup(func() { version = "" })
	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"

	for stamped, want := range map[string]string{
		"v1.2.3": "datum-network-mcp/v1.2.3" + platform,
		"":       "datum-network-mcp/" + serverVersion + platform,
	} {
		version = stamped

		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer abc")
		r.Header.Set(mcpserver.ProjectHeader, "my-project")
		deps, err := depsFromRequest(r, &rest.Config{Host: srv.URL})(context.Background())
		require.NoError(t, err)

		_, err = deps.Reader.ListNetworks(context.Background(), deps.Namespace)
		require.Error(t, err)
		fromAPI := seen()
		require.NotEmpty(t, fromAPI)
		for _, userAgent := range fromAPI {
			assert.Equal(t, want, userAgent)
		}
	}
}
