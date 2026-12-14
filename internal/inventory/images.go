package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/kastl-dev/kastl/internal/image"
)

// Image is a container image built by kastl.
type Image struct {
	// Ref is the full reference, e.g. localhost/kastl-proj:latest.
	Ref  string
	Size int64
	// VM is the VM the image was built for (image.Label).
	VM string
}

// ImagesOf returns the references of the images in images that belong to the VM name.
func ImagesOf(images []Image, name string) []string {
	var refs []string
	for _, img := range images {
		if img.VM == name {
			refs = append(refs, img.Ref)
		}
	}
	return refs
}

// ImageStore lists and removes kastl images.
type ImageStore interface {
	// List returns all images built by kastl: labeled with image.Label and named like the
	// base or final image of that VM (image.BaseImage, image.FinalImage).
	List(ctx context.Context) ([]Image, error)
	// Remove deletes the given image references.
	Remove(ctx context.Context, refs []string) error
}

// PodmanImages is the ImageStore of the local podman storage.
type PodmanImages struct{}

// List implements ImageStore.
func (PodmanImages) List(ctx context.Context) ([]Image, error) {
	out, err := exec.CommandContext(ctx, "podman", "image", "ls", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("podman image ls: %w", err)
	}
	return parseImageList(out)
}

// parseImageList extracts kastl images from podman image ls JSON output.
// Images from read-only additional image stores (e.g. the host storage shared into a
// container) belong to another environment and are skipped.
func parseImageList(data []byte) ([]Image, error) {
	var entries []struct {
		Names    []string          `json:"Names"`
		Size     int64             `json:"Size"`
		ReadOnly bool              `json:"ReadOnly"`
		Labels   map[string]string `json:"Labels"`
	}
	err := json.Unmarshal(data, &entries)
	if err != nil {
		return nil, fmt.Errorf("decode podman image list: %w", err)
	}

	var images []Image
	for _, e := range entries {
		if e.ReadOnly {
			continue
		}
		vm := e.Labels[image.Label]
		if vm == "" {
			continue
		}
		for _, name := range e.Names {
			// Other names are not kastl's: an image with the label under another name or tag
			// was built on top of a VM image (or tagged by the user) and is left alone.
			if name == image.BaseImage(vm) || name == image.FinalImage(vm) {
				images = append(images, Image{Ref: name, Size: e.Size, VM: vm})
			}
		}
	}
	return images, nil
}

// Remove implements ImageStore.
func (PodmanImages) Remove(ctx context.Context, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	args := append([]string{"image", "rm", "--"}, refs...)
	out, err := exec.CommandContext(ctx, "podman", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman image rm: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
