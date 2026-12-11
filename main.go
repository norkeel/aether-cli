// Command norkeel is the Norkeel command-line tool: it manages clusters, node
// pools, their network and kubeconfigs over the same REST API that the Bridge
// and the Terraform/OpenTofu provider use.
package main

import (
	"os"

	"github.com/norkeel/aether-cli/internal/cli"
)

// version is set at release time by GoReleaser (-X main.version=...).
var version = "dev"

func main() {
	os.Exit(cli.Execute(version, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
