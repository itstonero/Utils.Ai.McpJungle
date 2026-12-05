package approval

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/mcpjungle/mcpjungle/internal/migrations"
	"gorm.io/gorm"
)

// testDB returns an isolated in-memory SQLite database with migrations applied.
func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open test database: %v", err)
	}
	if err := migrations.Migrate(db); err != nil {
		t.Fatalf("failed to migrate test database: %v", err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		if sqlDB != nil {
			_ = sqlDB.Close()
		}
	})
	return db
}
