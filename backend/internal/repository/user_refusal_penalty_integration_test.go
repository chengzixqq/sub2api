//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUserRefusalDisableUntilOwnership(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "restriction-" + uuid.NewString() + "@example.com"})
	other := mustCreateUser(t, client, &service.User{Email: "restriction-" + uuid.NewString() + "@example.com"})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_user_state WHERE user_id=$1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_penalties WHERE user_id IN ($1,$2)", user.ID, other.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id IN ($1,$2)", user.ID, other.ID)
	})
	var penaltyID int64
	now := time.Now().UTC().Truncate(time.Microsecond)
	until := now.Add(time.Hour)
	require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO refusal_penalties(user_id,kind,scope_type,strike_no,starts_at,ends_at) VALUES($1,'disable','all',2,$2,$3) RETURNING id`, user.ID, now.Add(-time.Minute), until).Scan(&penaltyID))
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO refusal_user_state(user_id,disabled_by_penalty_id) VALUES($1,$2)`, user.ID, penaltyID)
	require.NoError(t, err)
	repo, ok := NewUserRepository(client, integrationDB).(service.RefusalDisableRepository)
	require.True(t, ok)
	for _, tc := range []struct {
		name, kind, status                        string
		owner                                     int64
		start, end                                time.Time
		lifted, overridden, linked, deleted, want bool
	}{
		{name: "active_owned", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Minute), end: until, linked: true, want: true},
		{name: "block", kind: "block", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Minute), end: until, linked: true},
		{name: "expired", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Hour), end: now.Add(-time.Minute), linked: true},
		{name: "future", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(time.Minute), end: until, linked: true},
		{name: "lifted", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Minute), end: until, lifted: true, linked: true},
		{name: "overridden", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Minute), end: until, overridden: true, linked: true},
		{name: "unowned", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Minute), end: until},
		{name: "wrong_user", kind: "disable", status: service.StatusDisabled, owner: other.ID, start: now.Add(-time.Minute), end: until, linked: true},
		{name: "healthy", kind: "disable", status: service.StatusActive, owner: user.ID, start: now.Add(-time.Minute), end: until, linked: true},
		{name: "deleted", kind: "disable", status: service.StatusDisabled, owner: user.ID, start: now.Add(-time.Minute), end: until, linked: true, deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := integrationDB.ExecContext(ctx, `UPDATE users SET status=$2,deleted_at=CASE WHEN $3 THEN NOW() ELSE NULL END WHERE id=$1`, user.ID, tc.status, tc.deleted)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET user_id=$2,kind=$3,starts_at=$4,ends_at=$5,lifted_at=CASE WHEN $6 THEN NOW() ELSE NULL END,overridden_at=CASE WHEN $7 THEN NOW() ELSE NULL END WHERE id=$1`, penaltyID, tc.owner, tc.kind, tc.start, tc.end, tc.lifted, tc.overridden)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_user_state SET disabled_by_penalty_id=CASE WHEN $3 THEN $2::bigint ELSE NULL END WHERE user_id=$1`, user.ID, penaltyID, tc.linked)
			require.NoError(t, err)
			got, err := repo.RefusalDisableUntil(ctx, user.ID)
			require.NoError(t, err)
			if tc.want {
				require.WithinDuration(t, until, got, time.Microsecond)
			} else {
				require.True(t, got.IsZero())
			}
		})
	}
}
