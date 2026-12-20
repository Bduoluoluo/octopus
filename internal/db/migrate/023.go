package migrate

import (
	"github.com/xuanli27/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterBeforeAutoMigration(Migration{Version: 23, Up: migrateStatsHourlyPrimaryKey})
}

// Existing MySQL AUTO_INCREMENT columns normally generate another ID even
// when the insert explicitly supplies 0. SQLite and PostgreSQL accept 0.
func migrateStatsHourlyPrimaryKey(db *gorm.DB) error {
	if db.Dialector.Name() != "mysql" || !db.Migrator().HasTable(&model.StatsHourly{}) {
		return nil
	}
	columns, err := db.Migrator().ColumnTypes(&model.StatsHourly{})
	if err != nil {
		return err
	}
	for _, column := range columns {
		if auto, ok := column.AutoIncrement(); column.Name() == "hour" && ok && auto {
			return db.Migrator().AlterColumn(&model.StatsHourly{}, "Hour")
		}
	}
	return nil
}
