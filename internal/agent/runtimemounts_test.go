package agent

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeMounter stands in for the kernel.
type fakeMounter struct {
	mx      sync.Mutex
	tags    map[string]bool
	mounted map[string]string
	busy    bool
	err     error
}

func (f *fakeMounter) tagPresent(tag string) bool {
	f.mx.Lock()
	defer f.mx.Unlock()
	return f.tags[tag]
}

func (f *fakeMounter) mount(tag, name string) (uint64, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.mounted[name] = tag
	return 42, nil
}

func (f *fakeMounter) unmount(name string, force bool) error {
	if f.busy && !force {
		return errMountBusy
	}
	delete(f.mounted, name)
	return nil
}

func newTestRuntimeMounts(t *testing.T) (*runtimeMounts, *fakeMounter) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mounter := &fakeMounter{tags: map[string]bool{"kastl-rt1": true}, mounted: map[string]string{}}
	return &runtimeMounts{
		logger:     logger,
		changes:    newHostChanges(logger, nil),
		mounter:    mounter,
		mounts:     map[string]string{},
		tagTimeout: 200 * time.Millisecond,
		pollEvery:  10 * time.Millisecond,
	}, mounter
}

func TestRuntimeMountsMount(t *testing.T) {
	r, mounter := newTestRuntimeMounts(t)

	target, err := r.mount("kastl-rt1", "docs")
	require.NoError(t, err)
	assert.Equal(t, "/mnt/host/docs", target)
	assert.Equal(t, "kastl-rt1", mounter.mounted["docs"])
	_, ok := r.changes.share("kastl-rt1")
	assert.True(t, ok, "host changes reach it")

	_, err = r.mount("kastl-rt1", "other")
	assert.ErrorContains(t, err, "mounted already")
	_, err = r.mount("kastl-rt2", "docs")
	assert.ErrorContains(t, err, "docs is mounted already")

	// A share that never shows up (no hot-plug in the kernel after all).
	start := time.Now()
	_, err = r.mount("kastl-rt2", "late")
	assert.ErrorContains(t, err, "did not appear in the VM")
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond)
	// One that shows up while the agent waits.
	go func() {
		time.Sleep(50 * time.Millisecond)
		mounter.mx.Lock()
		mounter.tags["kastl-rt3"] = true
		mounter.mx.Unlock()
	}()
	_, err = r.mount("kastl-rt3", "soon")
	require.NoError(t, err)

	mounter.tags["kastl-rt4"] = true
	mounter.err = errors.New("fsmount: no such device")
	_, err = r.mount("kastl-rt4", "broken")
	assert.ErrorContains(t, err, "no such device")
	assert.NotContains(t, r.mounts, "broken")
}

func TestRuntimeMountsRefusals(t *testing.T) {
	r, _ := newTestRuntimeMounts(t)
	for _, tc := range []struct{ tag, name, want string }{
		{"kastl-mount0", "x", "invalid tag"}, // A boot share.
		{"kastl-rt0", "x", "invalid tag"},
		{"kastl-rt1,x", "x", "invalid tag"},
		{"kastl-rt1", "", "mount name"},
		{"kastl-rt1", "../etc", "mount name"},
		{"kastl-rt1", "Docs", "mount name"},
		{"kastl-rt1", "-x", "mount name"},
		{"kastl-rt1", strings.Repeat("a", 33), "mount name"},
	} {
		_, err := r.mount(tc.tag, tc.name)
		assert.ErrorContains(t, err, tc.want, tc.tag+" "+tc.name)
	}

	r.notReady = "the guest kernel has no PCI hot-plug (a custom vm.kernel?)"
	_, err := r.mount("kastl-rt1", "x")
	assert.ErrorContains(t, err, "no PCI hot-plug")
	assert.Equal(t, HotplugResponse{Reason: r.notReady}, r.hotplug())
}

func TestRuntimeMountsHandlers(t *testing.T) {
	r, mounter := newTestRuntimeMounts(t)
	mux := http.NewServeMux()
	r.handlers(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	do := func(method, path, body string) (int, string) {
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close() // Read.
		return resp.StatusCode, strings.TrimSpace(string(data))
	}

	code, body := do(http.MethodGet, "/v1/mounts/hotplug", "")
	assert.Equal(t, http.StatusOK, code)
	var hotplug HotplugResponse
	require.NoError(t, json.Unmarshal([]byte(body), &hotplug))
	assert.True(t, hotplug.Supported)

	code, body = do(http.MethodPost, "/v1/mounts", `{"tag":"kastl-rt1","name":"docs"}`)
	assert.Equal(t, http.StatusCreated, code)
	assert.JSONEq(t, `{"target":"/mnt/host/docs"}`, body)
	code, _ = do(http.MethodPost, "/v1/mounts", `{"tag":`)
	assert.Equal(t, http.StatusBadRequest, code)
	code, body = do(http.MethodPost, "/v1/mounts", `{"tag":"kastl-mount0","name":"x"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Contains(t, body, "invalid tag")

	mounter.busy = true
	code, _ = do(http.MethodDelete, "/v1/mounts/docs", "")
	assert.Equal(t, http.StatusConflict, code)
	code, _ = do(http.MethodDelete, "/v1/mounts/docs?force=1", "")
	assert.Equal(t, http.StatusNoContent, code)
	_, ok := r.changes.share("kastl-rt1")
	assert.False(t, ok)
	code, _ = do(http.MethodDelete, "/v1/mounts/docs", "")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestHotplugMissing(t *testing.T) {
	dir := t.TempDir()
	assert.Contains(t, hotplugMissing(filepath.Join(dir, "missing")), "no PCI hot-plug")
	assert.Contains(t, hotplugMissing(dir), "no PCI hot-plug", "no slots")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "3"), 0o755))
	assert.Empty(t, hotplugMissing(dir))
}

func TestKernelMounterTagPresent(t *testing.T) {
	sysfs := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "4"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sysfs, "4", "tag"), []byte("kastl-rt1\n"), 0o444))
	m := &kernelMounter{sysfsDir: sysfs}
	assert.True(t, m.tagPresent("kastl-rt1"))
	assert.False(t, m.tagPresent("kastl-rt2"))
	assert.False(t, (&kernelMounter{sysfsDir: filepath.Join(sysfs, "missing")}).tagPresent("kastl-rt1"))
}

func TestRuntimeMountsDropRemoved(t *testing.T) {
	r, mounter := newTestRuntimeMounts(t)
	mounter.tags["kastl-rt2"] = true
	_, err := r.mount("kastl-rt1", "docs")
	require.NoError(t, err)

	// The host removed the device without the agent (timeout, virtiofsd ended): its tag
	// left sysfs, the mount point is dead. The name is free again, even while the old
	// mount reported itself busy (it is detached).
	mounter.mx.Lock()
	delete(mounter.tags, "kastl-rt1")
	mounter.mx.Unlock()
	mounter.busy = true
	target, err := r.mount("kastl-rt2", "docs")
	require.NoError(t, err)
	assert.Equal(t, "/mnt/host/docs", target)
	assert.Equal(t, map[string]string{"docs": "kastl-rt2"}, r.mounts)
	_, ok := r.changes.share("kastl-rt1")
	assert.False(t, ok, "no forwarding to the removed share")

	// A mount whose device is still there keeps its name.
	_, err = r.mount("kastl-rt3", "docs")
	assert.ErrorContains(t, err, "docs is mounted already")

	// A dead mount point that cannot be detached keeps the name taken.
	mounter.mx.Lock()
	delete(mounter.tags, "kastl-rt2")
	mounter.mx.Unlock()
	mounter.err = errors.New("no")
	failing := &failingUnmounter{fakeMounter: mounter}
	r.mounter = failing
	_, err = r.mount("kastl-rt3", "docs")
	assert.ErrorContains(t, err, "docs is mounted already")
}

// failingUnmounter is a fakeMounter whose unmount fails.
type failingUnmounter struct{ *fakeMounter }

func (f *failingUnmounter) unmount(string, bool) error { return errors.New("detach failed") }
