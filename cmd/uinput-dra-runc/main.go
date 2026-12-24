// Command uinput-dra-runc is a drop-in replacement for runc that injects the
// device cgroup allow rules needed by Pods carrying the CDI-injected
// UINPUT_DRA_INPUT=1 marker into the OCI bundle config.json, then execs the
// real runc with all arguments unchanged.
package main

import (
	"fmt"
	"os"

	"uinput-dra-driver/internal/wrapper"
)

func main() {
	if err := wrapper.Execute(os.Args[1:], nil); err != nil {
		fmt.Fprintf(os.Stderr, "uinput-dra-runc: %v\n", err)
		os.Exit(1)
	}
}
