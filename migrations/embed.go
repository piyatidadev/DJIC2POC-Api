// Package migrations embeds the SQL migrations into the c2-server binary.
// Files follow golang-migrate naming: NNNN_name.up.sql / NNNN_name.down.sql.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
