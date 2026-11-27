// Package db embeds the hostres goose SQL migrations.
package db

import "embed"

// Migrations holds the embedded db/migrations/*.sql files.
//
//go:embed migrations/*.sql
var Migrations embed.FS
