// Package conf embeds the shipped default configuration so that the binary can
// start without an external file. Production deployments should still provide
// an explicit config file via -c.
package conf

import "embed"

// FS holds the embedded configuration files.
//
//go:embed *.yaml
var FS embed.FS
