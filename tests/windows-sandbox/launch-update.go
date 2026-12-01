//go:build focusd_sandbox_test

package main

import (
	"fmt"
	"os"

	"focusd/system"
)

func launchUpdate(path, checksum string) error {
	installer, err := os.Open(path)
	if err != nil {
		return err
	}
	defer installer.Close()

	stage, err := system.StageVerifiedInstallerZIP(installer, checksum, 128<<20)
	if err != nil {
		return err
	}
	defer stage.Close()
	return stage.Launch()
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: launch-update <installer.zip> <sha256>")
		os.Exit(2)
	}
	if err := launchUpdate(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
