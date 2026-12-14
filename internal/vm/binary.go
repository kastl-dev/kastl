package vm

import (
	"fmt"
	"os"

	"github.com/kastl-dev/kastl/internal/embedded"
)

// BinaryEnv overrides the cloud-hypervisor binary, e.g. for development.
const BinaryEnv = "KASTL_CLOUD_HYPERVISOR"

// EnsureBinary returns the cloud-hypervisor binary to run: $KASTL_CLOUD_HYPERVISOR if set,
// otherwise the binary embedded into kastl (built from vendored, signature-verified source).
func EnsureBinary() (string, error) {
	override := os.Getenv(BinaryEnv)
	if override == "" {
		return embedded.Path(embedded.CloudHypervisor)
	}

	info, err := os.Stat(override)
	if err != nil {
		return "", fmt.Errorf("%s: %w", BinaryEnv, err)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s: %s is not executable", BinaryEnv, override)
	}
	return override, nil
}
