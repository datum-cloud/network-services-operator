package interpreters

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResourceInterpretersMatchSingleSource(t *testing.T) {
	cmd := exec.Command("bash", "../../config/federation/interpreters/build.sh", "--check")
	output, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "run task generate-federation-interpreters and commit the result\n%s", output)
}
