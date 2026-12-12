package applecontainer

import (
	"context"
	"testing"

	"gorm.io/gorm"
)

func cleanupAppleTestClient(t *testing.T, client *Client, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Cancel delayed work, then drain the lifecycle lock before closing SQLite.
		client.recovery.Stop()
		unlock, err := client.lifecycle.Shutdown(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		for id := range client.timers {
			client.clearTimer(id)
		}
		if err := sqlDB.Close(); err != nil {
			t.Errorf("close Apple test database: %v", err)
		}
	})
}
