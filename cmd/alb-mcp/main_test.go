// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"go.datum.net/network-services-operator/internal/agent"
	"go.datum.net/network-services-operator/internal/mcpserver"
)

// TestNoToolTakesAProjectArgument pins why the project is a header. A tool
// argument is chosen by the model, and a model that could name its own project
// would be one prompt injection away from another tenant's load balancers.
func TestNoToolTakesAProjectArgument(t *testing.T) {
	base := &rest.Config{Host: "https://api.datum.net"}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer abc")
	r.Header.Set(mcpserver.ProjectHeader, "from-the-header")

	deps, err := depsFromRequest(r, base)(context.Background())
	require.NoError(t, err)
	assert.NotNil(t, deps.Reader)
	assert.Equal(t, "default", deps.Namespace,
		"objects live in the default namespace inside a project's control plane")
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
		"v1.2.3": "datum-alb-mcp/v1.2.3" + platform,
		"":       "datum-alb-mcp/" + serverVersion + platform,
	} {
		version = stamped

		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer abc")
		r.Header.Set(mcpserver.ProjectHeader, "my-project")
		deps, err := depsFromRequest(r, &rest.Config{Host: srv.URL})(context.Background())
		require.NoError(t, err)

		_, err = deps.Reader.ListProxies(context.Background(), deps.Namespace)
		require.Error(t, err)
		fromAPI := seen()
		require.NotEmpty(t, fromAPI)
		for _, userAgent := range fromAPI {
			assert.Equal(t, want, userAgent)
		}

		// Access logs are read with code shared with the plugin, over a raw
		// request that sets its own header.
		_, err = deps.Logs.QueryALBLogs(context.Background(), agent.ALBLogQuery{ProxyName: "my-app", Since: time.Hour})
		require.Error(t, err)
		assert.Equal(t, []string{want}, seen())
	}
}
