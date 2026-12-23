package main

import (
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// checkDatabaseDrivers keeps the original startup preflight without making the
// composition root import database/sql or either concrete driver. Driver
// registration and construction belong to the selected adapters.
func checkDatabaseDrivers() error {
	if err := postgres.CheckDriver(); err != nil {
		return err
	}
	return sqlite.CheckDriver()
}
