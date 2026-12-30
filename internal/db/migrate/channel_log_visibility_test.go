package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
)

func TestChannelLogVisibilityUpgrade(t *testing.T) {
	conn := openMigrationTestDB(t)
	require.NoError(t, conn.Exec("CREATE TABLE channels (id INTEGER PRIMARY KEY, name TEXT)").Error)
	require.NoError(t, conn.Exec("INSERT INTO channels (id, name) VALUES (7, 'legacy')").Error)
	require.NoError(t, conn.AutoMigrate(&model.Channel{}))
	var count int64
	require.NoError(t, conn.Model(&model.Channel{}).Where("id = 7 AND name = 'legacy' AND hide_logs = ?", false).Count(&count).Error)
	require.EqualValues(t, 1, count)
}
