// Package tests contains end-to-end tests that boot real kastl VMs with the built kastl binary.
//
// The tests are excluded from 'go test ./...' by the e2e build tag. They need everything a
// host needs to run kastl (/dev/kvm, podman, mkfs.ext4, ssh, git, passt, virtiofsd, unshare)
// plus internet access to pull the base image and install its packages.
//
//	task test:e2e
//	go test -tags e2e -v -timeout 60m ./tests/
//
// Environment:
//
//	KASTL_E2E_BIN   kastl binary to test (default: bin/kastl of this repository)
//	KASTL_E2E_KEEP  set to 1 to keep the temporary home (VM state, logs) for debugging
//
// All state (VM disks, sockets, podman storage, SSH and kastl config) lives in a temporary
// home directory, so the tests never touch the VMs or images of the current user.
package tests
