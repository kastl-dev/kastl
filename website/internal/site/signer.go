package site

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Signer is the release key of an allowed-signers file, as the install instructions show it.
type Signer struct {
	// Line is the allowed-signers line (principal and public key).
	Line string
	// Principal is the identity passed to ssh-keygen -Y verify -I.
	Principal string
	// Fingerprint is the key's SHA256 fingerprint.
	Fingerprint string
}

// readSigner reads the single release key of an allowed-signers file. The install instructions
// write exactly that line into a file for ssh-keygen -Y verify, so a file with several keys or
// options is refused instead of showing only a part of it.
func readSigner(file string) (Signer, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Signer{}, fmt.Errorf("read release signers: %w", err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		return Signer{}, fmt.Errorf("release signers %s: %d keys, want exactly one", file, len(lines))
	}
	principal, key, ok := strings.Cut(lines[0], " ")
	if !ok {
		return Signer{}, fmt.Errorf("release signers %s: no key after the principal", file)
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return Signer{}, fmt.Errorf("release signers %s: %w", file, err)
	}
	if len(options) > 0 || len(rest) > 0 {
		return Signer{}, fmt.Errorf("release signers %s: options or trailing data are not supported", file)
	}
	return Signer{Line: lines[0], Principal: principal, Fingerprint: ssh.FingerprintSHA256(pub)}, nil
}
