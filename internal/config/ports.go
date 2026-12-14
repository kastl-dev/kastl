package config

import (
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// MaxForwardPorts bounds the number of forwarded ports (ranges expanded, repository config
// and override together): each one is a listener on the host and in the guest, and the
// repository config is untrusted.
const MaxForwardPorts = 1024

// Ports is a list of TCP ports. In YAML each entry is a port number or an inclusive range
// "first-last" (e.g. "3000-3010"), expanded when decoded.
type Ports []int

// UnmarshalYAML decodes a sequence of port numbers and "first-last" ranges.
func (p *Ports) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("line %d: ports must be a list of ports or ranges like \"3000-3010\"", node.Line)
	}
	var out Ports
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: a port must be a number or a range like \"3000-3010\"", item.Line)
		}
		first, last, err := parsePortEntry(item.Value)
		if err != nil {
			return fmt.Errorf("line %d: %w", item.Line, err)
		}
		// Checked before expanding, so a huge list cannot exhaust memory.
		if len(out)+last-first+1 > MaxForwardPorts {
			return fmt.Errorf("line %d: more than %d ports", item.Line, MaxForwardPorts)
		}
		for port := first; port <= last; port++ {
			out = append(out, port)
		}
	}
	*p = out
	return nil
}

// parsePortEntry parses a port "8080" or a range "3000-3010" (first below last).
func parsePortEntry(value string) (int, int, error) {
	firstText, lastText, isRange := strings.Cut(value, "-")
	first, err := parsePortNumber(firstText)
	if err != nil {
		return 0, 0, err
	}
	if !isRange {
		return first, first, nil
	}
	last, err := parsePortNumber(lastText)
	if err != nil {
		return 0, 0, err
	}
	if last <= first {
		return 0, 0, fmt.Errorf("invalid port range %q: the first port must be below the last", value)
	}
	return first, last, nil
}

// parsePortNumber parses a port number in 1–65535 (digits only, no sign or spaces).
func parsePortNumber(text string) (int, error) {
	if text == "" || len(text) > 5 || strings.Trim(text, "0123456789") != "" {
		return 0, fmt.Errorf("invalid port %q", text)
	}
	port, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("invalid port %q: %w", text, err)
	}
	err = validatePort("port", port)
	if err != nil {
		return 0, fmt.Errorf("invalid port %q", text)
	}
	return port, nil
}

// FormatPorts formats ports compactly, consecutive ones as ranges in the given order,
// e.g. "3000-3010, 8080".
func FormatPorts(ports []int) string {
	parts := make([]string, 0, len(ports))
	for i := 0; i < len(ports); {
		end := i
		for end+1 < len(ports) && ports[end+1] == ports[end]+1 {
			end++
		}
		if end > i {
			parts = append(parts, fmt.Sprintf("%d-%d", ports[i], ports[end]))
		} else {
			parts = append(parts, strconv.Itoa(ports[i]))
		}
		i = end + 1
	}
	return strings.Join(parts, ", ")
}
