// Command hunk-mcp serves the Hunk bridge over MCP stdio. All behavior lives
// in internal/cli so the binary stays a thin process entry point.
package main

import (
	"os"

	"github.com/hangarbay/hunk.mcp/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
