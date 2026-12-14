package config

import (
	"errors"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Command is a command run inside the VM. It may be a string (interpreted by sh)
// or a list of strings (exec form, each element quoted as one word).
type Command struct {
	shell string
	args  []string
}

// UnmarshalYAML accepts either a scalar string or a sequence of strings.
func (c *Command) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return nil
		}
		err := node.Decode(&c.shell)
		if err != nil {
			return fmt.Errorf("decode command string: %w", err)
		}
		return nil
	case yaml.SequenceNode:
		err := node.Decode(&c.args)
		if err != nil {
			return fmt.Errorf("decode command list: %w", err)
		}
		return nil
	default:
		return errors.New("command must be a string or a list of strings")
	}
}

// Empty reports whether no command was specified.
func (c Command) Empty() bool {
	return c.shell == "" && len(c.args) == 0
}

// ShellString returns the command as a single string suitable for a remote POSIX shell.
func (c Command) ShellString() string {
	if len(c.args) == 0 {
		return c.shell
	}
	quoted := make([]string, len(c.args))
	for i, a := range c.args {
		quoted[i] = ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// ShellQuote quotes s for safe use as a single word in a POSIX shell.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:@%+,", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
