package embedded

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDigest is a valid hex encoded SHA256.
const testDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// validGPUBundle returns a valid bundle description.
func validGPUBundle() GPUBundle {
	return GPUBundle{
		Name:          "kastl-gpu-620.73.04-0123456789ab.img",
		SHA256:        testDigest,
		Size:          1 << 30,
		DriverVersion: "620.73.04",
		KernelRelease: "6.18.66",
		URL:           "https://git.example/org/kastl/releases/download/v1.0.0/kastl-gpu-620.73.04-0123456789ab.img",
	}
}

func TestGPUBundleName(t *testing.T) {
	assert.Equal(t, "kastl-gpu-620.73.04-0123456789ab.img", GPUBundleName("620.73.04", testDigest))
}

func TestGPUBundleValidate(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(b *GPUBundle)
		wantErr string
	}{
		{name: "valid", modify: func(*GPUBundle) {}},
		{name: "without URL", modify: func(b *GPUBundle) { b.URL = "" }},
		{name: "two-part driver version", modify: func(b *GPUBundle) {
			b.DriverVersion = "620.73"
			b.Name = GPUBundleName(b.DriverVersion, b.SHA256)
		}},
		{name: "upper case sha256", modify: func(b *GPUBundle) { b.SHA256 = strings.ToUpper(testDigest) }, wantErr: "invalid sha256"},
		{name: "short sha256", modify: func(b *GPUBundle) { b.SHA256 = "0123" }, wantErr: "invalid sha256"},
		{name: "empty sha256", modify: func(b *GPUBundle) { b.SHA256 = "" }, wantErr: "invalid sha256"},
		{name: "path in driver version", modify: func(b *GPUBundle) { b.DriverVersion = "../1" }, wantErr: `invalid driver version "../1"`},
		{name: "single number driver version", modify: func(b *GPUBundle) { b.DriverVersion = "620" }, wantErr: "invalid driver version"},
		{name: "empty driver version", modify: func(b *GPUBundle) { b.DriverVersion = "" }, wantErr: "invalid driver version"},
		{name: "wrong name", modify: func(b *GPUBundle) { b.Name = "kastl-gpu-620.73.04-ffffffffffff.img" }, wantErr: "unexpected name"},
		{name: "path as name", modify: func(b *GPUBundle) { b.Name = "../" + b.Name }, wantErr: "unexpected name"},
		{name: "size 0", modify: func(b *GPUBundle) { b.Size = 0 }, wantErr: "invalid size 0"},
		{name: "negative size", modify: func(b *GPUBundle) { b.Size = -1 }, wantErr: "invalid size -1"},
		{name: "http URL", modify: func(b *GPUBundle) { b.URL = "http://git.example/x.img" }, wantErr: "invalid url"},
		{name: "file URL", modify: func(b *GPUBundle) { b.URL = "file:///tmp/x.img" }, wantErr: "invalid url"},
		{name: "URL with a space", modify: func(b *GPUBundle) { b.URL = "https://git.example/x y.img" }, wantErr: "invalid url"},
		{name: "URL with a newline", modify: func(b *GPUBundle) { b.URL = "https://git.example/x.img\nX: y" }, wantErr: "invalid url"},
		{name: "URL with a tab", modify: func(b *GPUBundle) { b.URL = "https://git.example/\tx.img" }, wantErr: "invalid url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := validGPUBundle()
			tt.modify(&b)
			err := b.Validate()
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestParseGPUBundle(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    GPUBundle
		wantErr string
	}{
		{
			name: "valid",
			data: `{"name":"kastl-gpu-620.73.04-0123456789ab.img","sha256":"` + testDigest + `","size":42,"driverVersion":"620.73.04","kernelRelease":"6.18.66"}`,
			want: GPUBundle{Name: "kastl-gpu-620.73.04-0123456789ab.img", SHA256: testDigest, Size: 42, DriverVersion: "620.73.04", KernelRelease: "6.18.66"},
		},
		{name: "invalid JSON", data: `{"name":`, wantErr: "decode GPU bundle description"},
		{name: "wrong type", data: `{"size":"big"}`, wantErr: "decode GPU bundle description"},
		{name: "invalid content", data: `{"name":"x.img","sha256":"` + testDigest + `","size":42,"driverVersion":"620.73.04"}`, wantErr: "unexpected name"},
		{name: "empty object", data: `{}`, wantErr: "invalid sha256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseGPUBundle([]byte(tt.data))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Equal(t, GPUBundle{}, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBundle(t *testing.T) {
	b, err := Bundle()
	if len(gpuBundleJSON()) == 0 {
		assert.ErrorIs(t, err, ErrNoGPUBundle)
		return
	}
	require.NoError(t, err)
	assert.NoError(t, b.Validate())
}
