package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// firmwareClassPath is the kernel's extra firmware search path (CONFIG_FW_LOADER). The
	// driver requests nvidia/<version>/gsp_*.bin relative to it.
	firmwareClassPath = "/sys/module/firmware_class/parameters/path"
	// nvidiaLdconfigConf puts the driver libraries of the GPU bundle first into the dynamic
	// linker cache, ahead of a libcuda an image may carry (e.g. cuda-compat).
	nvidiaLdconfigConf = "/etc/ld.so.conf.d/000-kastl-nvidia.conf"
	// nvidiaSMILink makes nvidia-smi available on the default PATH.
	nvidiaSMILink = "/usr/local/bin/nvidia-smi"
	// glibcLoader is the dynamic loader of glibc on x86_64.
	glibcLoader = "/lib64/ld-linux-x86-64.so.2"
	// nvidiaMajor is the fixed character device major of the NVIDIA driver; nvidiactl is
	// its minor 255, the GPUs use the minors the driver reports.
	nvidiaMajor = 195
	// nvidiaCtlMinor is the minor of /dev/nvidiactl.
	nvidiaCtlMinor = 255
	// nvidiaGPUsDir lists the GPUs the driver bound, one directory per PCI address.
	nvidiaGPUsDir = "/proc/driver/nvidia/gpus"
	// modulesDisabledPath locks module loading until the next boot once set to 1.
	modulesDisabledPath = "kernel/modules_disabled"
	// nvidiaCDISpecPath is the CDI spec of the GPUs for podman, in one of its default spec
	// directories. /var/run points to /run (tmpfs) in the usual images: written on every boot,
	// never stale.
	nvidiaCDISpecPath = "/var/run/cdi/kastl-nvidia.json"
	// nvidiaCDIKind is the CDI kind of the GPUs, as the NVIDIA Container Toolkit names it:
	// --device nvidia.com/gpu=all.
	nvidiaCDIKind = "nvidia.com/gpu"
)

// nvidiaModules are the modules of the GPU bundle in load order (nvidia-uvm needs nvidia).
// CUDA needs both; display (modeset, drm) is not built.
func nvidiaModules() []string {
	return []string{"nvidia.ko", "nvidia-uvm.ko"}
}

// setupGPU sets up the NVIDIA driver if kastl attached a GPU bundle: it mounts the bundle at
// seed.GPUMountPoint, points the firmware loader at it, loads the signed modules, creates the
// device nodes for all users and registers the libraries with the dynamic linker. Without a
// bundle it removes what a previous boot with a GPU left on the root disk
// (cleanupNvidiaUserland). Problems are returned as warnings: the VM boots without GPU.
func setupGPU(logger *slog.Logger, r *reaper) []string {
	dev, err := findDiskBySerial(seed.GPUSerial)
	if err != nil {
		return cleanupNvidiaUserland(logger, r) // No GPU assigned to this VM.
	}

	err = mountGPUBundle(dev)
	if err != nil {
		return []string{fmt.Sprintf("GPU: %v", err)}
	}
	// The libraries and nvidia-smi are set up even if the driver does not load: nvidia-smi
	// then reports the missing driver instead of being missing itself.
	warnings := loadNvidiaDriver()
	warnings = append(warnings, setupNvidiaUserland(logger, r)...)
	if len(warnings) == 0 {
		logger.Info("GPU driver loaded", "bundle", dev)
	}
	return warnings
}

// loadNvidiaDriver points the firmware loader at the bundle, loads the modules and creates the
// device nodes and the CDI spec for containers. It returns warnings.
func loadNvidiaDriver() []string {
	err := writeFile(firmwareClassPath, filepath.Join(seed.GPUMountPoint, "firmware"), 0o644)
	if err != nil {
		return []string{fmt.Sprintf("GPU: set firmware path: %v", err)}
	}
	for _, module := range nvidiaModules() {
		err = loadModule(filepath.Join(seed.GPUMountPoint, "modules", module))
		if err != nil {
			return []string{fmt.Sprintf("GPU: %v", err)}
		}
	}
	minors, err := createNvidiaDevices("/proc", "/dev")
	if err != nil {
		return []string{fmt.Sprintf("GPU: %v", err)}
	}
	err = writeNvidiaCDISpec(nvidiaCDISpecPath, minors)
	if err != nil {
		return []string{fmt.Sprintf("GPU: containers: %v", err)}
	}
	return nil
}

// mountGPUBundle mounts the squashfs on kastl read-only at seed.GPUMountPoint.
func mountGPUBundle(dev string) error {
	err := os.MkdirAll(seed.GPUMountPoint, 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", seed.GPUMountPoint, err)
	}
	err = unix.Mount(dev, seed.GPUMountPoint, "squashfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, "")
	if err != nil {
		return fmt.Errorf("mount GPU bundle %s on %s: %w", dev, seed.GPUMountPoint, err)
	}
	return nil
}

// loadModule loads the kernel module at path. The kernel checks its signature
// (CONFIG_MODULE_SIG_FORCE): only modules signed during kastl's kernel build load.
func loadModule(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open module: %w", err)
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	err = unix.FinitModule(int(f.Fd()), "", 0)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("load module %s: %w", filepath.Base(path), moduleLoadError(err))
	}
	return nil
}

// moduleLoadError explains the errors finit_module returns for NVIDIA modules.
func moduleLoadError(err error) error {
	switch {
	case errors.Is(err, unix.ENODEV):
		return fmt.Errorf("%w (the driver took no NVIDIA GPU: the VM has none, it is older than Turing, or it did not "+
			"respond; the NVRM lines of the console log say why, 'kastl gpu list' on the host shows a GPU that lost power)", err)
	case errors.Is(err, unix.EKEYREJECTED), errors.Is(err, unix.ENOKEY):
		return fmt.Errorf("%w (signature does not match the kernel: the GPU bundle belongs to another kastl build)", err)
	case errors.Is(err, unix.EPERM):
		return fmt.Errorf("%w (module loading is locked)", err)
	}
	return err
}

// createNvidiaDevices creates /dev/nvidiactl, /dev/nvidia<minor> for every GPU the driver
// bound and /dev/nvidia-uvm(-tools), readable and writable by all users like the NVIDIA
// installer sets them up (there is no udev). procDir and devDir are /proc and /dev except in
// tests. It returns the device minors of the GPUs, sorted.
func createNvidiaDevices(procDir, devDir string) ([]int, error) {
	nodes := map[string]uint64{
		"nvidiactl": unix.Mkdev(nvidiaMajor, nvidiaCtlMinor),
	}

	var minors []int
	gpusDir := filepath.Join(procDir, strings.TrimPrefix(nvidiaGPUsDir, "/proc/"))
	entries, err := os.ReadDir(gpusDir)
	if err != nil {
		return nil, fmt.Errorf("list GPUs of the driver: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("the driver found no GPU")
	}
	for _, e := range entries {
		info, err := os.ReadFile(filepath.Join(gpusDir, e.Name(), "information"))
		if err != nil {
			return nil, fmt.Errorf("read GPU %s: %w", e.Name(), err)
		}
		minor, err := parseDeviceMinor(string(info))
		if err != nil {
			return nil, fmt.Errorf("GPU %s: %w", e.Name(), err)
		}
		nodes["nvidia"+strconv.Itoa(minor)] = unix.Mkdev(nvidiaMajor, uint32(minor))
		minors = append(minors, minor)
	}

	devices, err := os.ReadFile(filepath.Join(procDir, "devices"))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(procDir, "devices"), err)
	}
	uvmMajor, err := parseCharMajor(string(devices), "nvidia-uvm")
	if err != nil {
		return nil, err
	}
	nodes["nvidia-uvm"] = unix.Mkdev(uvmMajor, 0)
	nodes["nvidia-uvm-tools"] = unix.Mkdev(uvmMajor, 1)

	for name, number := range nodes {
		err = createCharDevice(filepath.Join(devDir, name), number)
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(minors)
	return minors, nil
}

// nvidiaCDISpec is the Container Device Interface spec (kind nvidia.com/gpu) of the GPUs with
// the device minors: 'podman run --device nvidia.com/gpu=all' (or =<minor>) gets their device
// nodes, the common nodes and the GPU bundle read-only at seed.GPUMountPoint, the path of the
// NVIDIA Container Toolkit layout that CUDA images put on their LD_LIBRARY_PATH and PATH. It
// needs no nvidia-container-toolkit in the image. CDI 0.5.0 (device names may start with a digit):
// podman 4.3 and newer; 4.1 and 4.2 only read 0.4.0.
func nvidiaCDISpec(minors []int) ([]byte, error) {
	type deviceNode struct {
		Path string `json:"path"`
	}
	type mount struct {
		HostPath      string   `json:"hostPath"`
		ContainerPath string   `json:"containerPath"`
		Options       []string `json:"options"`
	}
	type containerEdits struct {
		DeviceNodes []deviceNode `json:"deviceNodes,omitempty"`
		Mounts      []mount      `json:"mounts,omitempty"`
	}
	type device struct {
		Name           string         `json:"name"`
		ContainerEdits containerEdits `json:"containerEdits"`
	}
	spec := struct {
		CDIVersion     string         `json:"cdiVersion"`
		Kind           string         `json:"kind"`
		Devices        []device       `json:"devices"`
		ContainerEdits containerEdits `json:"containerEdits"`
	}{
		CDIVersion: "0.5.0",
		Kind:       nvidiaCDIKind,
		ContainerEdits: containerEdits{
			DeviceNodes: []deviceNode{{Path: "/dev/nvidiactl"}, {Path: "/dev/nvidia-uvm"}, {Path: "/dev/nvidia-uvm-tools"}},
			Mounts: []mount{{
				HostPath:      seed.GPUMountPoint,
				ContainerPath: seed.GPUMountPoint,
				Options:       []string{"ro", "nosuid", "nodev", "bind"},
			}},
		},
	}
	all := device{Name: "all"}
	for _, minor := range minors {
		node := deviceNode{Path: "/dev/nvidia" + strconv.Itoa(minor)}
		spec.Devices = append(spec.Devices, device{
			Name:           strconv.Itoa(minor),
			ContainerEdits: containerEdits{DeviceNodes: []deviceNode{node}},
		})
		all.ContainerEdits.DeviceNodes = append(all.ContainerEdits.DeviceNodes, node)
	}
	spec.Devices = append(spec.Devices, all)
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode CDI spec: %w", err)
	}
	return append(data, '\n'), nil
}

// writeNvidiaCDISpec writes the CDI spec of the GPUs (nvidiaCDISpec) to path.
func writeNvidiaCDISpec(path string, minors []int) error {
	data, err := nvidiaCDISpec(minors)
	if err != nil {
		return err
	}
	err = os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	return writeFile(path, string(data), 0o644)
}

// createCharDevice (re)creates the character device path with mode 0666.
func createCharDevice(path string, number uint64) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	err = unix.Mknod(path, unix.S_IFCHR|0o666, int(number))
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	// mknod applies the umask.
	err = os.Chmod(path, 0o666)
	if err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// parseDeviceMinor returns the "Device Minor" of a /proc/driver/nvidia/gpus/<bdf>/information
// file.
func parseDeviceMinor(info string) (int, error) {
	scanner := bufio.NewScanner(strings.NewReader(info))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), ":")
		if !ok || strings.TrimSpace(key) != "Device Minor" {
			continue
		}
		minor, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || minor < 0 || minor >= nvidiaCtlMinor {
			return 0, fmt.Errorf("invalid device minor %q", strings.TrimSpace(value))
		}
		return minor, nil
	}
	return 0, errors.New("no device minor in the driver information")
}

// parseCharMajor returns the major number of the character device driver name in the format
// of /proc/devices.
func parseCharMajor(devices, name string) (uint32, error) {
	inChar := false
	scanner := bufio.NewScanner(strings.NewReader(devices))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "Character devices:":
			inChar = true
			continue
		case line == "Block devices:":
			inChar = false
			continue
		case !inChar:
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != name {
			continue
		}
		major, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("invalid major of %s: %q", name, fields[0])
		}
		return uint32(major), nil
	}
	return 0, fmt.Errorf("no character device %s registered", name)
}

// setupNvidiaUserland registers the driver libraries with the dynamic linker of the image and
// links nvidia-smi into /usr/local/bin. Both live on the root disk, which every build
// recreates. The NVIDIA userland needs glibc: a musl image gets a warning.
func setupNvidiaUserland(logger *slog.Logger, r *reaper) []string {
	var warnings []string
	err := os.MkdirAll(filepath.Dir(nvidiaSMILink), 0o755)
	if err == nil {
		err = replaceSymlink(filepath.Join(seed.GPUMountPoint, "bin", "nvidia-smi"), nvidiaSMILink)
	}
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("GPU: link nvidia-smi: %v", err))
	}

	// The NVIDIA userland is built against glibc; musl images (Alpine) cannot load it, and
	// their ldconfig is a stub.
	_, err = os.Stat(glibcLoader)
	if err != nil {
		return append(warnings, "GPU: the image has no glibc ("+glibcLoader+"); the NVIDIA driver libraries "+
			"need a glibc image (e.g. Debian, Ubuntu, Fedora), not musl/Alpine")
	}
	ldconfig := lookPath("ldconfig", systemPath)
	if ldconfig == "" {
		return append(warnings, "GPU: the image has no ldconfig to register the NVIDIA driver libraries")
	}
	err = os.MkdirAll(filepath.Dir(nvidiaLdconfigConf), 0o755)
	if err == nil {
		err = writeFile(nvidiaLdconfigConf, filepath.Join(seed.GPUMountPoint, "lib64")+"\n", 0o644)
	}
	if err != nil {
		return append(warnings, fmt.Sprintf("GPU: register driver libraries: %v", err))
	}
	err = runLdconfig(r, ldconfig)
	if err != nil {
		return append(warnings, fmt.Sprintf("GPU: %v", err))
	}
	logger.Info("registered the NVIDIA driver libraries", "dir", filepath.Join(seed.GPUMountPoint, "lib64"))
	return warnings
}

// runLdconfig runs the image's ldconfig, which rebuilds the dynamic linker cache.
func runLdconfig(r *reaper, ldconfig string) error {
	cmd := exec.Command(ldconfig)
	cmd.Env = []string{"PATH=" + systemPath}
	cmd.Dir = "/"
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	status, err := r.start(cmd)
	if err != nil {
		return err
	}
	ws := <-status
	if ws.Signaled() || ws.ExitStatus() != 0 {
		return fmt.Errorf("ldconfig failed (exit code %d)", ws.ExitStatus())
	}
	return nil
}

// cleanupNvidiaUserland removes what setupNvidiaUserland and loadNvidiaDriver of a previous
// boot with a GPU bundle left on the root disk, which persists until the next build: the
// dynamic linker configuration (then ldconfig drops the libraries from its cache), the
// nvidia-smi symlink, which would dangle, and the CDI spec if /var/run is not a tmpfs. It
// returns warnings.
func cleanupNvidiaUserland(logger *slog.Logger, r *reaper) []string {
	confRemoved, warnings := removeNvidiaLeftovers("/")
	if !confRemoved {
		return warnings
	}
	ldconfig := lookPath("ldconfig", systemPath)
	if ldconfig == "" {
		return warnings
	}
	err := runLdconfig(r, ldconfig)
	if err != nil {
		return append(warnings, fmt.Sprintf("GPU cleanup: %v", err))
	}
	logger.Info("removed the NVIDIA driver libraries of a previous boot from the linker cache")
	return warnings
}

// removeNvidiaLeftovers removes the files below root that a boot with a GPU bundle created,
// but only if they are kastl's: the linker configuration with kastl's content, the nvidia-smi
// symlink pointing into the bundle and the CDI spec with kastl's name. It reports whether the
// linker configuration was removed and returns warnings.
func removeNvidiaLeftovers(root string) (bool, []string) {
	var (
		warnings    []string
		confRemoved bool
	)
	conf := filepath.Join(root, nvidiaLdconfigConf)
	info, err := os.Lstat(conf)
	if err == nil && info.Mode().IsRegular() {
		data, err := os.ReadFile(conf)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("GPU cleanup: read %s: %v", conf, err))
		} else if string(data) == filepath.Join(seed.GPUMountPoint, "lib64")+"\n" {
			err = removeIfExists(conf)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("GPU cleanup: %v", err))
			} else {
				confRemoved = true
			}
		}
	}

	link := filepath.Join(root, nvidiaSMILink)
	target, err := os.Readlink(link)
	if err == nil && target == filepath.Join(seed.GPUMountPoint, "bin", "nvidia-smi") {
		err = removeIfExists(link)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("GPU cleanup: %v", err))
		}
	}

	err = removeIfExists(filepath.Join(root, nvidiaCDISpecPath))
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("GPU cleanup: %v", err))
	}
	return confRemoved, warnings
}

// removeIfExists removes path (a symlink itself, not its target); a missing path or a
// file where a directory above it should be is no error.
func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTDIR) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// replaceSymlink points link at target, replacing a previous symlink but no other file.
func replaceSymlink(target, link string) error {
	info, err := os.Lstat(link)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("stat %s: %w", link, err)
	case info.Mode()&os.ModeSymlink == 0:
		return fmt.Errorf("%s exists and is not a symlink", link)
	default:
		err = os.Remove(link)
		if err != nil {
			return fmt.Errorf("remove %s: %w", link, err)
		}
	}
	err = os.Symlink(target, link)
	if err != nil {
		return fmt.Errorf("create %s: %w", link, err)
	}
	return nil
}

// lockModules disables module loading until the next boot (kernel.modules_disabled=1). VMs
// without a GPU are locked by the kernel command line already; GPU VMs after setupGPU loaded
// the NVIDIA modules. Nobody in the guest can load a module afterwards, not even root.
func lockModules(procSys string) error {
	err := os.WriteFile(filepath.Join(procSys, modulesDisabledPath), []byte("1\n"), 0o644)
	if errors.Is(err, os.ErrNotExist) {
		return nil // A kernel without module support (custom vm.kernel).
	}
	if err != nil {
		return fmt.Errorf("lock module loading: %w", err)
	}
	return nil
}
