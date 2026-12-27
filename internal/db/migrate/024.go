package migrate

import (
	"github.com/xuanli27/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterBeforeAutoMigration(Migration{Version: 24, Up: migrateChannelCompactMode})
}

func migrateChannelCompactMode(db *gorm.DB) error {
	if db == nil || !db.Migrator().HasTable(&model.Channel{}) || db.Migrator().HasColumn(&model.Channel{}, "compact_mode") {
		return nil
	}
	return db.Migrator().AddColumn(&model.Channel{}, "CompactMode")
}
