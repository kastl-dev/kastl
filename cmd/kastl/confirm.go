package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// errAborted is returned when the user declines a confirmation prompt.
var errAborted = errors.New("aborted")

// confirm prints prompt followed by " [y/N] " and returns errAborted unless the user
// answers y or yes on stdin.
func confirm(prompt string) error {
	return confirmFrom(os.Stdin, os.Stdout, prompt)
}

// confirmFrom is confirm with explicit input and output.
func confirmFrom(in io.Reader, out io.Writer, prompt string) error {
	answer, err := ask(in, out, prompt+" [y/N] ")
	if err != nil {
		return err
	}

	answer = strings.ToLower(answer)
	if answer != "y" && answer != "yes" {
		return errAborted
	}
	return nil
}

// confirmTyped prints prompt and returns errAborted unless the user types want exactly on
// stdin. Use it for destructive actions where a plain y/N is too easy to confirm by accident.
func confirmTyped(prompt, want string) error {
	return confirmTypedFrom(os.Stdin, os.Stdout, prompt, want)
}

// confirmTypedFrom is confirmTyped with explicit input and output.
func confirmTypedFrom(in io.Reader, out io.Writer, prompt, want string) error {
	answer, err := ask(in, out, prompt+" ")
	if err != nil {
		return err
	}

	if answer != want {
		return errAborted
	}
	return nil
}

// ask prints prompt and returns the trimmed answer line. A final line without newline
// is accepted; closed input without any answer is an error.
func ask(in io.Reader, out io.Writer, prompt string) (string, error) {
	_, err := fmt.Fprint(out, prompt)
	if err != nil {
		return "", fmt.Errorf("print confirmation prompt: %w", err)
	}

	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", fmt.Errorf("read confirmation: %w", err)
	}
	return strings.TrimSpace(line), nil
}
