// SPDX-License-Identifier: AGPL-3.0-only

package util

import (
	"fmt"
	goruntime "runtime"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

const (
	resourceManagerGroup   = "resourcemanager.miloapis.com"
	resourceManagerVersion = "v1alpha1"

	ResourceNamespace = "default"
	FieldManager      = "datumctl-alb"
	CAFileEnv         = "DATUM_CA_FILE"
	RequestTimeout    = 30 * time.Second
)

func ProjectControlPlaneURL(apiHost, projectID string) string {
	return fmt.Sprintf("https://%s/apis/%s/%s/projects/%s/control-plane",
		apiHost, resourceManagerGroup, resourceManagerVersion, projectID)
}

func NewScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := networkingv1alpha.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("registering networking scheme: %w", err)
	}
	if err := envoygatewayv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("registering envoy gateway scheme: %w", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("registering core scheme: %w", err)
	}
	return scheme, nil
}

var pluginVersion string

// SetVersion records the version the plugin binary was stamped with.
func SetVersion(v string) { pluginVersion = v }

func UserAgent() string {
	return ProductUserAgent("datumctl-"+brand.Command, pluginVersion)
}

// ProductUserAgent formats the User-Agent a Datum client sends:
// "<product>/<version> (<GOOS>/<GOARCH>)". The platform names the client behind
// every API call from the first product token alone, so version is reduced to
// characters that cannot end that token early, and is "dev" when nothing is left.
func ProductUserAgent(product, version string) string {
	version = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '+', r == '-':
			return r
		}
		return -1
	}, version)
	if version == "" {
		version = "dev"
	}
	return fmt.Sprintf("%s/%s (%s/%s)", product, version, goruntime.GOOS, goruntime.GOARCH)
}
