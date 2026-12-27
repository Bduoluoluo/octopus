package migrate

import (
	"testing"

	"github.com/xuanli27/octopus/internal/model"
)

func TestMigrateChannelCompactMode(t *testing.T) {
	conn := openMigrationTestDB(t)
	if err := conn.Exec(`CREATE TABLE channels (id INTEGER PRIMARY KEY, name TEXT)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(`INSERT INTO channels (id, name) VALUES (7, 'legacy')`).Error; err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"auto", "native"} {
		if err := migrateChannelCompactMode(conn); err != nil {
			t.Fatal(err)
		}
		var channel model.Channel
		if err := conn.First(&channel, 7).Error; err != nil {
			t.Fatal(err)
		}
		if channel.Name != "legacy" || channel.CompactMode != want {
			t.Fatalf("expected legacy channel with mode %s, got %+v", want, channel)
		}
		if err := conn.Model(&channel).Update("compact_mode", "native").Error; err != nil {
			t.Fatal(err)
		}
	}
}
