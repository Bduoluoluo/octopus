package op

import (
	"testing"
	"time"

	"github.com/xuanli27/octopus/internal/db"
	"github.com/xuanli27/octopus/internal/model"
)

func TestHourlySnapshotsPreserveMidnight(t *testing.T) {
	ctx := setupBackupTestDB(t)
	today := time.Now().Format("20060102")
	var hours [24]model.StatsHourly
	for hour := range hours {
		hours[hour] = model.StatsHourly{Hour: hour, Date: today}
		hours[hour].RequestSuccess = int64(hour + 1)
	}
	for i := 0; i < 3; i++ {
		hours[0].RequestSuccess++
		if err := persistStatsSnapshots(ctx, model.StatsTotal{ID: 1}, model.StatsDaily{Date: today}, hours, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	var saved []model.StatsHourly
	if err := db.GetDB().Order("hour").Find(&saved).Error; err != nil {
		t.Fatal(err)
	}
	if len(saved) != len(hours) {
		t.Fatalf("got %d rows after repeated snapshots, want 24", len(saved))
	}
	for hour, row := range saved {
		if row != hours[hour] {
			t.Fatalf("hour %d: got %+v, want %+v", hour, row, hours[hour])
		}
	}
}
