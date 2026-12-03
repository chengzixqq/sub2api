package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type usageLogDrainDriver struct{ execs *atomic.Int64 }

func (d usageLogDrainDriver) Open(string) (driver.Conn, error) {
	return usageLogDrainConn(d), nil
}

type usageLogDrainConn struct{ execs *atomic.Int64 }

func (c usageLogDrainConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (usageLogDrainConn) Close() error { return nil }

func (usageLogDrainConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transactions are not supported")
}

func (c usageLogDrainConn) ExecContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.execs.Add(1)
	return driver.RowsAffected(1), nil
}

func TestUsageLogRepositoryDrainFlushesQueuedBestEffortBatch(t *testing.T) {
	var execs atomic.Int64
	db := sql.OpenDB(usageLogDrainConnector{driver: usageLogDrainDriver{execs: &execs}})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	repo := &usageLogRepository{
		sql:                 db,
		db:                  db,
		bestEffortBatchCh:   make(chan usageLogBestEffortRequest, 1),
		bestEffortBatchDone: make(chan struct{}),
	}
	go func() {
		defer close(repo.bestEffortBatchDone)
		repo.runBestEffortBatcher(db)
	}()

	request := usageLogBestEffortRequest{
		prepared: prepareUsageLogInsert(&service.UsageLog{
			APIKeyID:     42,
			RequestID:    "drain-test-request",
			Model:        "model",
			InputTokens:  3,
			OutputTokens: 5,
			TotalCost:    0.25,
			ActualCost:   0.25,
			CreatedAt:    time.Now().UTC(),
		}),
		apiKeyID: 42,
		resultCh: make(chan error, 1),
	}
	repo.bestEffortBatchCh <- request

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, repo.Drain(ctx))
	require.NoError(t, <-request.resultCh)
	require.EqualValues(t, 1, execs.Load())
}

type usageLogDrainConnector struct{ driver driver.Driver }

func (c usageLogDrainConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open("")
}
func (c usageLogDrainConnector) Driver() driver.Driver { return c.driver }
