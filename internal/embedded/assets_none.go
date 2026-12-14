//go:build !embedvm

package embedded

// assets returns no assets: kastl was built without the embedvm tag.
func assets() map[string]asset {
	return nil
}

// gpuBundleJSON returns nothing: kastl was built without the embedvm tag.
func gpuBundleJSON() []byte {
	return nil
}
