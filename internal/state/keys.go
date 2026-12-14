package state

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// EnsureKey loads the ed25519 private key at path or generates a new one.
// The public key is written next to it with a .pub suffix (and restored if missing).
// Both files are written atomically. It returns the public key in authorized_keys format.
func EnsureKey(path, comment string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			return "", fmt.Errorf("parse ssh key %s: %w", path, err)
		}
		line := authorizedKey(signer.PublicKey(), comment)
		err = ensurePublicKey(path+".pub", line)
		if err != nil {
			return "", err
		}
		return line, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read ssh key %s: %w", path, err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate ed25519 key: %w", err)
	}

	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", fmt.Errorf("marshal ssh key: %w", err)
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("convert public key: %w", err)
	}
	line := authorizedKey(sshPub, comment)

	// Write the public key first: a crash in between leaves no private key, so the
	// next run generates a fresh pair instead of keeping a key without .pub.
	err = WriteFileAtomic(path+".pub", []byte(line+"\n"), 0o644)
	if err != nil {
		return "", fmt.Errorf("write public key: %w", err)
	}
	err = WriteFileAtomic(path, pem.EncodeToMemory(block), 0o600)
	if err != nil {
		return "", fmt.Errorf("write ssh key: %w", err)
	}
	return line, nil
}

// ensurePublicKey writes line to path unless it already contains it.
func ensurePublicKey(path, line string) error {
	data, err := os.ReadFile(path)
	if err == nil && strings.TrimSpace(string(data)) == line {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read public key %s: %w", path, err)
	}
	err = WriteFileAtomic(path, []byte(line+"\n"), 0o644)
	if err != nil {
		return fmt.Errorf("write public key: %w", err)
	}
	return nil
}

// authorizedKey formats a public key as a single authorized_keys line.
func authorizedKey(pub ssh.PublicKey, comment string) string {
	line := string(ssh.MarshalAuthorizedKey(pub))
	line = line[:len(line)-1] // Strip trailing newline.
	if comment != "" {
		line += " " + comment
	}
	return line
}
