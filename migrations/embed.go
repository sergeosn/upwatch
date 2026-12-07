// Package migrations embeds the goose SQL migrations (SPEC FR-32, §6) into the binary.
package migrations

import "embed"

// FS holds every *.sql migration in this directory, named <version>_<description>.sql.
//
//go:embed *.sql
var FS embed.FS
