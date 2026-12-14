package image

import (
	"fmt"
	"os"

	"github.com/kastl-dev/kastl/internal/embedded"
)

// EnsureKernel returns the kernel to boot: the configured path if set, otherwise the
// kernel embedded into kastl (built from the vendored, signature-verified kernel.org source).
func EnsureKernel(configured string) (string, error) {
	if configured == "" {
		return embedded.Path(embedded.Kernel)
	}

	_, err := os.Stat(configured)
	if err != nil {
		return "", fmt.Errorf("kernel %s: %w", configured, err)
	}
	return configured, nil
}
