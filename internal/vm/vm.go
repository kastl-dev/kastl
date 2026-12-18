// Package vm starts cloud-hypervisor and talks to its REST API.
package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/seed"
)

// guestCID is the vsock context ID of the guest.
const guestCID = 3

// Spec describes a VM to start.
type Spec struct {
	Kernel      string
	CPUs        int
	MemoryBytes int64
	// Nested exposes hardware virtualization to the guest (VMs inside the VM).
	Nested      bool
	RootDisk    string
	DataDisk    string
	SeedDisk    string
	APISocket   string
	VsockSocket string
	// ConsoleSocket is where cloud-hypervisor serves the serial console (the daemon reads it).
	ConsoleSocket string
	// PasstSocket enables a vhost-user network device if not empty.
	PasstSocket string
	// FS are virtiofs devices backed by virtiofsd.
	FS []FS
	// GPUs are the PCI addresses of host GPUs passed through with VFIO (normalized, e.g.
	// 0000:01:00.0). They need GPUBundle.
	GPUs []string `json:",omitempty"`
	// GPUBundle is the verified GPU bundle image (signed NVIDIA modules, firmware, driver
	// userland), attached read-only for the agent.
	GPUBundle string `json:",omitempty"`
}

// FS is a virtiofs device.
type FS struct {
	Tag    string
	Socket string
}

// Cmdline returns the guest kernel command line. panic=-1 reboots immediately on a kernel
// panic (e.g. when the agent as PID 1 dies); with --guest-reset-action exit-vmm the VMM then
// exits instead of leaving a hung VM behind. The root disk is mounted read-only, so the agent
// can check it with e2fsck before remounting it read-write.
//
// Without the GPU bundle, module loading is locked before init starts (kernel.modules_disabled):
// the kernel only accepts the NVIDIA modules signed during its build anyway, and those come only
// with the bundle. With the bundle the agent locks it after loading them.
func Cmdline(gpuBundle bool) string {
	cmdline := "console=ttyS0 root=/dev/vda ro rootfstype=ext4 panic=-1 init=" + seed.AgentPath
	if !gpuBundle {
		cmdline += " sysctl.kernel.modules_disabled=1"
	}
	return cmdline
}

// Validate checks that the paths and tags of the spec can be passed to cloud-hypervisor.
// Its option syntax separates key=value pairs with commas and has no escaping, so a
// comma in a path would split the option and silently change its meaning.
func (s Spec) Validate() error {
	values := map[string]string{
		"kernel":         s.Kernel,
		"root disk":      s.RootDisk,
		"data disk":      s.DataDisk,
		"seed disk":      s.SeedDisk,
		"api socket":     s.APISocket,
		"vsock socket":   s.VsockSocket,
		"console socket": s.ConsoleSocket,
		"passt socket":   s.PasstSocket,
	}
	for _, fs := range s.FS {
		values["virtiofs tag "+fs.Tag] = fs.Tag
		values["virtiofs socket "+fs.Tag] = fs.Socket
	}
	values["GPU bundle"] = s.GPUBundle
	for _, address := range s.GPUs {
		if !pciAddressRe.MatchString(address) {
			return fmt.Errorf("GPU %q: not a normalized PCI address", address)
		}
	}
	if len(s.GPUs) > 0 && s.GPUBundle == "" {
		return errors.New("GPUs need the GPU bundle")
	}
	for name, value := range values {
		if strings.ContainsAny(value, ",\x00") {
			return fmt.Errorf("%s %q: cloud-hypervisor does not support commas in paths", name, value)
		}
	}
	return nil
}

// Args returns the cloud-hypervisor command line arguments for the spec.
// Call Validate first; Args does not check the values.
func (s Spec) Args() []string {
	args := []string{
		"--api-socket", "path=" + s.APISocket,
		"--kernel", s.Kernel,
		"--cmdline", Cmdline(s.GPUBundle != ""),
		"--cpus", s.cpusOption(),
		// Shared memory is required for vhost-user devices (passt, later virtiofs).
		"--memory", fmt.Sprintf("size=%dM,shared=on", s.MemoryBytes>>20),
		// Disk order defines /dev/vda (root); the agent locates the others by serial.
		// sparse=on advertises discard, so the agent's periodic fstrim shrinks the images.
		"--disk",
		"path=" + s.RootDisk + ",serial=" + seed.RootSerial + ",image_type=raw,sparse=on",
		"path=" + s.DataDisk + ",serial=" + seed.DataSerial + ",image_type=raw,sparse=on",
		// sparse defaults to on; the read-only seed cannot punch holes, so cloud-hypervisor
		// would warn on every start that the backend lacks sparse support.
		"path=" + s.SeedDisk + ",readonly=on,serial=" + seed.SeedSerial + ",image_type=raw,sparse=off",
	}
	if s.GPUBundle != "" {
		args = append(args, "path="+s.GPUBundle+",readonly=on,serial="+seed.GPUSerial+",image_type=raw,sparse=off")
	}
	if len(s.GPUs) == 0 {
		// Free page reporting returns memory the guest no longer uses to the host. With
		// shared=on memory cloud-hypervisor punches holes into the memfd. Not with a
		// passed-through device: its DMA needs the whole guest memory pinned.
		args = append(args, "--balloon", "size=0,free_page_reporting=on")
	}
	args = append(args,
		"--vsock", fmt.Sprintf("cid=%d,socket=%s", guestCID, s.VsockSocket),
		"--serial", "socket="+s.ConsoleSocket,
		"--console", "off",
		// Guest power off or reboot ends the VMM, so the daemon notices and shuts down.
		"--guest-shutdown-action", "exit-vmm",
		"--guest-reset-action", "exit-vmm",
	)
	if len(s.GPUs) > 0 {
		// VFIO through iommufd (the legacy container/group backend is deprecated); no
		// peer-to-peer DMA between devices, as in cloud-hypervisor's own GPU tests. The device
		// is opened through its /dev/vfio/devices/vfioN node and /dev/iommu.
		args = append(args, "--platform", "iommufd=on,vfio_p2p_dma=off", "--device")
		for _, address := range s.GPUs {
			args = append(args, "path=/sys/bus/pci/devices/"+address+"/")
		}
	}
	if s.PasstSocket != "" {
		args = append(args, "--net", "vhost_user=true,socket="+s.PasstSocket)
	}
	if len(s.FS) > 0 {
		args = append(args, "--fs")
		for _, fs := range s.FS {
			args = append(args, "tag="+fs.Tag+",socket="+fs.Socket)
		}
	}
	return args
}

// cpusOption returns the value of the --cpus option. Without nested=on, cloud-hypervisor
// hides VMX/SVM from the guest.
func (s Spec) cpusOption() string {
	option := "boot=" + strconv.Itoa(s.CPUs)
	if s.Nested {
		option += ",nested=on"
	}
	return option
}

// Client is a minimal cloud-hypervisor REST API client over its Unix socket.
type Client struct {
	http *http.Client
}

// NewClient returns a client for the API socket at path.
func NewClient(socketPath string) *Client {
	// No idle connections: the API server accepts only a few at a time, and every daemon
	// command (stop, runtime mounts) may use its own client.
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		http: &http.Client{Transport: transport, Timeout: 10 * time.Second},
	}
}

// State returns the VM state, e.g. "Running" or "Shutdown".
func (c *Client) State(ctx context.Context) (string, error) {
	body, err := c.do(ctx, http.MethodGet, "vm.info", nil)
	if err != nil {
		return "", err
	}

	return parseState(body)
}

// parseState extracts the state field of a vm.info response.
func parseState(body string) (string, error) {
	// Avoid a full schema; only the state field is needed.
	var info struct {
		State string `json:"state"`
	}
	err := json.Unmarshal([]byte(body), &info)
	if err != nil {
		return "", fmt.Errorf("decode vm.info: %w", err)
	}
	if info.State == "" {
		return "", errors.New("vm.info: state missing in response")
	}
	return info.State, nil
}

// PowerButton presses the guest's ACPI power button.
func (c *Client) PowerButton(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodPut, "vm.power-button", nil)
	return err
}

// ShutdownVMM stops the VM (if running) and terminates the cloud-hypervisor process.
func (c *Client) ShutdownVMM(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodPut, "vmm.shutdown", nil)
	return err
}

// AddFS hot-plugs a virtiofs device served by the vhost-user socket. id names the device
// for RemoveDevice; cloud-hypervisor refuses an id in use (also one the guest never
// released). Its values must not contain commas, like those of Spec (see Validate).
func (c *Client) AddFS(ctx context.Context, id, tag, socket string) error {
	for _, value := range []string{id, tag, socket} {
		if strings.ContainsAny(value, ",\x00") {
			return fmt.Errorf("add-fs %q: cloud-hypervisor does not support commas", value)
		}
	}
	_, err := c.do(ctx, http.MethodPut, "vm.add-fs", map[string]string{"id": id, "tag": tag, "socket": socket})
	return err
}

// RemoveDevice asks the guest to release the device id and removes it once it did. The
// request returns at once; a guest without PCI hot-plug never releases it.
func (c *Client) RemoveDevice(ctx context.Context, id string) error {
	_, err := c.do(ctx, http.MethodPut, "vm.remove-device", map[string]string{"id": id})
	return err
}

// do performs an API request with the JSON body payload (nil: none) and returns the
// response body.
func (c *Client) do(ctx context.Context, method, endpoint string, payload any) (string, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return "", fmt.Errorf("encode %s request: %w", endpoint, err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/api/v1/"+endpoint, body)
	if err != nil {
		return "", fmt.Errorf("create %s request: %w", endpoint, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("cloud-hypervisor %s: %w", endpoint, err)
	}
	defer func() {
		_ = resp.Body.Close() // Body is read below.
	}()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read %s response: %w", endpoint, err)
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("cloud-hypervisor %s: %s: %s", endpoint, resp.Status, strings.TrimSpace(string(data)))
	}
	return string(data), nil
}

// pciAddressRe matches a normalized PCI address (config.ParsePCIAddress).
var pciAddressRe = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-1][0-9a-f]\.[0-7]$`)
