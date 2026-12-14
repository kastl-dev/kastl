// Command lfs-transfer is the Git LFS pure SSH transfer server installed into kastl VMs
// as git-lfs-transfer. git-lfs on the host runs it over SSH to upload and download
// LFS objects:
//
//	git-lfs-transfer <path> upload|download
package main

import (
	"fmt"
	"os"

	"github.com/kastl-dev/kastl/internal/lfstransfer"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: git-lfs-transfer <path> upload|download")
		os.Exit(2)
	}

	err := lfstransfer.Serve(os.Stdin, os.Stdout, os.Args[1], lfstransfer.Operation(os.Args[2]))
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-lfs-transfer: %v\n", err)
		os.Exit(1)
	}
}
