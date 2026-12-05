// Command hcloud-fip-ha keeps Hetzner Cloud Floating IPs on a healthy Kubernetes node.
//
// Nothing is implemented yet; see docs/requirements.md and docs/design.md.
package main

import (
	"flag"
	"fmt"
	"os"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	fmt.Fprintln(os.Stderr, "hcloud-fip-ha: not implemented yet, see docs/requirements.md")
	os.Exit(1)
}
