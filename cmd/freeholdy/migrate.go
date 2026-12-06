package main

import (
	"fmt"
	"os"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
)

// runMigrate brings the database to the current schema: the steps of the old
// migrate_db.sh, then any missing tables. An optional argument names the database file
// (migrate_db.sh took one); the default is {DATA_DIR}/freeholdy.db.
func runMigrate(args []string) error {
	path := db.Path(config.S.DataDir)
	if len(args) > 0 {
		path = args[0]
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		fmt.Printf("No database at '%s' — it will be created with the full schema on first start.\n", path)
		return nil
	}
	conn, err := db.Open(path)
	if err != nil {
		return err
	}
	defer conn.Close()
	fmt.Printf("Database '%s':\n", path)
	return db.Prepare(conn, os.Stdout)
}
