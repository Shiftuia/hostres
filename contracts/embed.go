// Package contracts embeds the authoritative hostres JSON Schema files.
package contracts

import "embed"

// V1 holds the embedded contracts/v1/*.schema.json files.
//
//go:embed v1/*.schema.json
var V1 embed.FS
