// Package buildinfo reports the factory release version.
package buildinfo

// Version is the product version stamped into binaries and MCP server info.
// Release builds set it with -X. An unstamped binary reports dev.
var Version = "dev"
