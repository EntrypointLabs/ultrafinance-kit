// Package postgres opens the bun connection pool every UltraFinance service uses.
//
// It builds the DSN from config without ever printing the password, adds an
// optional query logger, reports health, and runs a service's migrations
// under a Postgres advisory lock so only one replica migrates at a time.
package postgres
