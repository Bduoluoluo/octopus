package migrate

import (
	"testing"

	"github.com/xuanli27/octopus/internal/model"
)

func TestRetiredCompactModeMigration(t *testing.T) {
	conn := openMigrationTestDB(t)
	if err := conn.AutoMigrate(&model.Channel{}); err != nil {
		t.Fatal(err)
	}
	if conn.Migrator().HasColumn(&model.Channel{}, "compact_mode") {
		t.Fatal("fresh databases should not contain a compaction mode")
	}
	if err := conn.Exec("ALTER TABLE channels ADD COLUMN compact_mode TEXT NOT NULL DEFAULT 'auto'").Error; err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec("INSERT INTO channels (id, name, compact_mode) VALUES (7, 'legacy', 'compatible')").Error; err != nil {
		t.Fatal(err)
	}
	if err := conn.AutoMigrate(&model.Channel{}); err != nil {
		t.Fatal(err)
	}
	var legacy struct{ Name, CompactMode string }
	if err := conn.Table("channels").Where("id = ?", 7).Take(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	if legacy.Name != "legacy" || legacy.CompactMode != "compatible" {
		t.Fatalf("existing channel data changed: %+v", legacy)
	}
}
