// SPDX-License-Identifier: AGPL-3.0-only

package util

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProductUserAgent(t *testing.T) {
	t.Parallel()

	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{name: "release", version: "v0.37.0", want: "datumctl-alb/v0.37.0"},
		{name: "git describe", version: "v0.37.0-3-gabc1234-dirty", want: "datumctl-alb/v0.37.0-3-gabc1234-dirty"},
		{name: "build metadata", version: "1.2.3+build_4", want: "datumctl-alb/1.2.3+build_4"},
		{name: "unstamped", version: "", want: "datumctl-alb/dev"},
		{name: "would split the product token", version: " v1.2.3 (evil)/x\n", want: "datumctl-alb/v1.2.3evilx"},
		{name: "nothing usable", version: " (/) ", want: "datumctl-alb/dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want+platform, ProductUserAgent("datumctl-alb", tt.version))
		})
	}
}
