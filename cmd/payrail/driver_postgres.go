//go:build postgres

package main

// Register the pgx database/sql driver only in binaries that opt into
// PostgreSQL support. The in-memory build remains free of external dependencies.
import _ "github.com/jackc/pgx/v5/stdlib"
