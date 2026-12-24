// Command uinput-dra-testctl is a self-contained static test workload for the
// uinput/uhid DRA driver. It creates virtual input devices through the
// standard /dev/uinput and /dev/uhid interfaces, probes /dev/input access
// (including mknod and bind-mount paths) and reports machine-readable
// JSON-lines results on stdout.
package main

import (
	"os"

	"uinput-dra-driver/internal/testapp"
)

func main() {
	os.Exit(testapp.Run(os.Args[1:], os.Stdout, os.Stderr))
}
