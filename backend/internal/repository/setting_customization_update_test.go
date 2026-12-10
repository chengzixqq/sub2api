package repository

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSettingRepositoryCustomizationUpdate(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit", true: "validation rollback"}[reject], func(t *testing.T) {
			accounts, mock := newDispatchPolicyRepositoryMock(t)
			repo := &settingRepository{client: accounts.client}
			key := service.SettingKeyClaudeCustomization
			mock.ExpectBegin()
			mock.ExpectExec(`INSERT INTO settings .*ON CONFLICT \(key\) DO NOTHING`).
				WithArgs(key).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`SELECT value FROM settings WHERE key=\$1 FOR UPDATE`).
				WithArgs(key).WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(`{"gemini_identity_patch_enabled":true}`))
			validationErr := errors.New("invalid customization")
			if reject {
				mock.ExpectRollback()
			} else {
				mock.ExpectExec(`UPDATE settings SET value=\$2,updated_at=NOW\(\) WHERE key=\$1`).
					WithArgs(key, `{"gemini_identity_patch_enabled":true,"openai_rejected_field_retry_enabled":true}`).
					WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			}
			err := repo.UpdateClaudeCustomization(t.Context(), func(raw string) (string, error) {
				require.JSONEq(t, `{"gemini_identity_patch_enabled":true}`, raw)
				if reject {
					return "", validationErr
				}
				return `{"gemini_identity_patch_enabled":true,"openai_rejected_field_retry_enabled":true}`, nil
			})
			if reject {
				require.ErrorIs(t, err, validationErr)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
