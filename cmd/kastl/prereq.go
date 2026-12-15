package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

// requirement is a host prerequisite checked before building or starting a VM.
type requirement struct {
	name  string
	check func() error
	hint  string
}

// commandRequirement requires an executable in PATH.
func commandRequirement(command, hint string) requirement {
	return requirement{
		name: command,
		check: func() error {
			_, err := exec.LookPath(command)
			return err
		},
		hint: hint,
	}
}

// buildRequirements are needed to build the root disk.
func buildRequirements() []requirement {
	return []requirement{
		commandRequirement("podman", "install podman"),
		commandRequirement("mkfs.ext4", "install e2fsprogs"),
		// The image build hides the host .git in a private mount namespace (image.Build).
		commandRequirement("unshare", "install util-linux"),
		commandRequirement("mount", "install util-linux"),
		commandRequirement("find", "install findutils"),
	}
}

// startRequirements are needed to start the VM with the current config.
func (w *workspace) startRequirements() []requirement {
	reqs := append(buildRequirements(),
		requirement{
			name:  "/dev/kvm",
			check: checkKVM,
			hint:  "enable KVM and add your user to the kvm group",
		},
		commandRequirement("ssh", "install openssh"),
		commandRequirement("git", "install git"),
	)

	if w.Cfg.Network.InternetEnabled() {
		// The options of vmnet.PasstArgs and the pasta namespace that older releases lack.
		// The egress proxy (proxy mode) replaces passt; pasta connects it to the host.
		hint := "install a recent passt (includes pasta), or set network.internet: false"
		if !w.Cfg.ProxyMode() {
			reqs = append(reqs,
				optionsRequirement("passt", []string{"--vhost-user", "--dns-host", "--dns-forward", "--no-map-gw"}, hint))
		}
		reqs = append(reqs,
			optionsRequirement("pasta", []string{"--config-net", "--dns-forward", "--no-map-gw", "--tcp-ns"}, hint))
	}
	if len(w.Cfg.Mounts) > 0 {
		reqs = append(reqs,
			requirement{
				name: "virtiofsd",
				check: func() error {
					_, err := vmfs.FindVirtiofsd()
					return err
				},
				hint: "install virtiofsd, or remove mounts",
			},
			commandRequirement("unshare", "install util-linux"),
		)
	}
	// Memory is validated by the config; an unparsable value only skips the memlock check.
	memory, _ := config.ParseSize(w.Cfg.VM.Memory)
	reqs = append(reqs, w.gpuRequirements(memory)...)
	return reqs
}

// checkKVM verifies that /dev/kvm can be opened read-write.
func checkKVM() error {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// sysModuleDir holds the parameters of loaded kernel modules.
const sysModuleDir = "/sys/module"

// checkNestedKVM verifies that the loaded KVM vendor module (below moduleDir) allows
// nested virtualization, which vm.nested needs to expose VMX/SVM to the guest.
func checkNestedKVM(moduleDir string) error {
	for _, module := range []string{"kvm_intel", "kvm_amd"} {
		data, err := os.ReadFile(filepath.Join(moduleDir, module, "parameters", "nested"))
		if errors.Is(err, os.ErrNotExist) {
			continue // Module of the other CPU vendor, or not loaded.
		}
		if err != nil {
			return fmt.Errorf("read %s nested parameter: %w", module, err)
		}

		value := strings.TrimSpace(string(data))
		if value == "1" || value == "Y" {
			return nil
		}
		return fmt.Errorf("nested virtualization is disabled on the host "+
			"(enable with 'options %s nested=1' in /etc/modprobe.d and reload %s)", module, module)
	}
	return errors.New("no KVM vendor module (kvm_intel, kvm_amd) is loaded on the host")
}

// checkRequirements runs all checks and reports every missing prerequisite at once.
func checkRequirements(reqs []requirement) error {
	var missing []string
	for _, req := range reqs {
		err := req.check()
		if err != nil {
			missing = append(missing, fmt.Sprintf("  - %s: %v (%s)", req.name, err, req.hint))
		}
	}
	if len(missing) > 0 {
		return errors.New("missing host prerequisites:\n" + strings.Join(missing, "\n"))
	}
	return nil
}

// helpTimeout bounds running a tool with --help.
const helpTimeout = 5 * time.Second

// optionsRequirement requires an executable in PATH whose --help lists all options, e.g.
// options added by newer releases.
func optionsRequirement(command string, options []string, hint string) requirement {
	return requirement{
		name: command,
		check: func() error {
			path, err := exec.LookPath(command)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), helpTimeout)
			defer cancel()
			// The exit status of --help differs between versions; only the text matters.
			out, _ := exec.CommandContext(ctx, path, "--help").CombinedOutput()
			return missingOptions(string(out), options)
		},
		hint: hint,
	}
}

// missingOptions reports the options that help does not mention.
func missingOptions(help string, options []string) error {
	var missing []string
	for _, option := range options {
		if !strings.Contains(help, option) {
			missing = append(missing, option)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("too old, lacks %s", strings.Join(missing, ", "))
	}
	return nil
}
