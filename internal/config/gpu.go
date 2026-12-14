package config

import (
	"fmt"
	"regexp"
	"strings"
)

// pciAddressRe matches a PCI address with optional domain: [dddd:]bb:dd.f (hexadecimal).
var pciAddressRe = regexp.MustCompile(`^(?:([0-9a-f]{4}):)?([0-9a-f]{2}):([0-1][0-9a-f])\.([0-7])$`)

// ParsePCIAddress validates a PCI address as shown by lspci or 'kastl gpu list' ("01:00.0" or
// "0000:01:00.0") and returns it normalized with domain and in lower case. The result is safe
// as a path component below /sys/bus/pci/devices and in cloud-hypervisor options.
func ParsePCIAddress(address string) (string, error) {
	match := pciAddressRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(address)))
	if match == nil {
		return "", fmt.Errorf("invalid PCI address %q (expected e.g. 01:00.0 or 0000:01:00.0)", address)
	}
	domain := match[1]
	if domain == "" {
		domain = "0000"
	}
	return fmt.Sprintf("%s:%s:%s.%s", domain, match[2], match[3], match[4]), nil
}
