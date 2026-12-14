package embedded

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrNoGPUBundle is returned when kastl was built without a GPU bundle.
var ErrNoGPUBundle = errors.New("kastl was built without a GPU bundle (build with 'task build')")

// GPUBundle describes the GPU bundle that belongs to this kastl build: a squashfs image with the
// NVIDIA modules signed for the embedded kernel, GSP firmware and the driver userland. It is
// too large to embed, so only its description is; the image is installed next to kastl
// (/usr/lib/kastl/gpu/ by the host OS) or downloaded, and only used if its SHA256 matches.
type GPUBundle struct {
	// Name is the file name, kastl-gpu-<driver version>-<first 12 digits of SHA256>.img.
	Name string `json:"name"`
	// SHA256 is the hex encoded SHA256 of the image.
	SHA256 string `json:"sha256"`
	// Size is the image size in bytes.
	Size int64 `json:"size"`
	// DriverVersion is the NVIDIA driver version, e.g. 620.73.04.
	DriverVersion string `json:"driverVersion"`
	// KernelRelease is the guest kernel the modules are built for, e.g. 6.18.66.
	KernelRelease string `json:"kernelRelease"`
	// URL is where the bundle can be downloaded (a release asset), empty if the build set none.
	URL string `json:"url,omitempty"`
}

// driverVersionRe matches NVIDIA driver versions (also a safe file name component).
var driverVersionRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}$`)

// GPUBundleName returns the file name of a GPU bundle: driver version and hash make it unique
// per build (the modules are signed with a key of that build).
func GPUBundleName(driverVersion, sha256 string) string {
	return "kastl-gpu-" + driverVersion + "-" + sha256[:12] + ".img"
}

// Validate checks the description, so its name can be used as a file name and URL component.
func (b GPUBundle) Validate() error {
	if !digestRe.MatchString(b.SHA256) {
		return fmt.Errorf("GPU bundle: invalid sha256 %q", b.SHA256)
	}
	if !driverVersionRe.MatchString(b.DriverVersion) {
		return fmt.Errorf("GPU bundle: invalid driver version %q", b.DriverVersion)
	}
	if b.Name != GPUBundleName(b.DriverVersion, b.SHA256) {
		return fmt.Errorf("GPU bundle: unexpected name %q", b.Name)
	}
	if b.URL != "" && (!strings.HasPrefix(b.URL, "https://") || strings.ContainsAny(b.URL, " \t\n")) {
		return fmt.Errorf("GPU bundle: invalid url %q", b.URL)
	}
	if b.Size <= 0 {
		return fmt.Errorf("GPU bundle: invalid size %d", b.Size)
	}
	return nil
}

// Bundle returns the description of the GPU bundle built together with this kastl.
func Bundle() (GPUBundle, error) {
	data := gpuBundleJSON()
	if len(data) == 0 {
		return GPUBundle{}, ErrNoGPUBundle
	}
	return parseGPUBundle(data)
}

// parseGPUBundle decodes and validates a bundle description.
func parseGPUBundle(data []byte) (GPUBundle, error) {
	var b GPUBundle
	err := json.Unmarshal(data, &b)
	if err != nil {
		return GPUBundle{}, fmt.Errorf("decode GPU bundle description: %w", err)
	}
	err = b.Validate()
	if err != nil {
		return GPUBundle{}, err
	}
	return b, nil
}
