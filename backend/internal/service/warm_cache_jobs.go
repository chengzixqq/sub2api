package service

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

// RunCacheLeaderJob runs a bounded cache maintenance job on one instance at a time.
func RunCacheLeaderJob(ctx context.Context, locks LeaderLockCache, db *sql.DB, key string, run func() error) error {
	// The caller sets a deadline shorter than the lock lifetime.
	release, ok := tryAcquireSingletonLeaderLock(ctx, locks, db, key, uuid.NewString(), 2*time.Minute)
	if !ok {
		return nil
	}
	defer release()
	return run()
}
