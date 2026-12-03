package repository

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestCheckMigrationPreflightFS_AllowsUnappliedSuffixAndCompatibleChecksum(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	fsys := fstest.MapFS{
		"001_init.sql":    &fstest.MapFile{Data: []byte(" SELECT 1;\n")},
		"002_compat.sql":  &fstest.MapFile{Data: []byte("SELECT 2;")},
		"003_pending.sql": &fstest.MapFile{Data: []byte("SELECT 3;")},
	}
	exact := migrationChecksum("SELECT 1;")
	current := migrationChecksum("SELECT 2;")
	legacy := "legacy-compatible-checksum"

	previousRule, hadRule := migrationChecksumCompatibilityRules["002_compat.sql"]
	migrationChecksumCompatibilityRules["002_compat.sql"] = newMigrationChecksumCompatibilityRule(current, legacy)
	t.Cleanup(func() {
		if hadRule {
			migrationChecksumCompatibilityRules["002_compat.sql"] = previousRule
			return
		}
		delete(migrationChecksumCompatibilityRules, "002_compat.sql")
	})

	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename", "checksum"}).
			AddRow("001_init.sql", exact).
			AddRow("002_compat.sql", legacy))

	report, err := checkMigrationPreflightFS(context.Background(), db, fsys)
	require.NoError(t, err)
	require.True(t, report.Valid())
	require.Equal(t, 3, report.EmbeddedCount)
	require.Equal(t, 2, report.AppliedCount)
	require.Equal(t, []string{"003_pending.sql"}, report.Pending)
	require.Empty(t, report.Missing)
	require.Empty(t, report.Extra)
	require.Empty(t, report.ChecksumMismatches)
	require.Equal(t, []MigrationChecksumResult{
		{
			Filename:         "001_init.sql",
			DatabaseChecksum: exact,
			FileChecksum:     exact,
			Status:           MigrationChecksumExact,
		},
		{
			Filename:         "002_compat.sql",
			DatabaseChecksum: legacy,
			FileChecksum:     current,
			Status:           MigrationChecksumCompatible,
		},
	}, report.Checksums)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCheckMigrationPreflightFS_ReportsExtraMismatchAndSequenceGap(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	fsys := fstest.MapFS{
		"001_init.sql":    &fstest.MapFile{Data: []byte("SELECT 1;")},
		"002_missing.sql": &fstest.MapFile{Data: []byte("SELECT 2;")},
		"003_later.sql":   &fstest.MapFile{Data: []byte("SELECT 3;")},
		"004_pending.sql": &fstest.MapFile{Data: []byte("SELECT 4;")},
	}
	exact := migrationChecksum("SELECT 1;")
	fileChecksum := migrationChecksum("SELECT 3;")

	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename", "checksum"}).
			AddRow("001_init.sql", exact).
			AddRow("003_later.sql", "unexpected-checksum").
			AddRow("999_removed.sql", "orphan-checksum"))

	report, err := checkMigrationPreflightFS(context.Background(), db, fsys)
	require.NoError(t, err)
	require.False(t, report.Valid())
	require.Equal(t, []string{"002_missing.sql"}, report.Missing)
	require.Equal(t, []string{"004_pending.sql"}, report.Pending)
	require.Equal(t, []AppliedMigration{{Filename: "999_removed.sql", Checksum: "orphan-checksum"}}, report.Extra)
	require.Equal(t, []MigrationChecksumResult{{
		Filename:         "003_later.sql",
		DatabaseChecksum: "unexpected-checksum",
		FileChecksum:     fileChecksum,
		Status:           MigrationChecksumMismatch,
	}}, report.ChecksumMismatches)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCheckMigrationPreflightFS_EmptyDatabaseHasOnlyPendingSuffix(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename", "checksum"}))

	report, err := checkMigrationPreflightFS(context.Background(), db, fstest.MapFS{
		"001_init.sql":  &fstest.MapFile{Data: []byte("SELECT 1;")},
		"002_empty.sql": &fstest.MapFile{Data: []byte(" \n\t")},
		"003_next.sql":  &fstest.MapFile{Data: []byte("SELECT 3;")},
	})
	require.NoError(t, err)
	require.True(t, report.Valid())
	require.Equal(t, []string{"001_init.sql", "003_next.sql"}, report.Pending)
	require.Equal(t, 2, report.EmbeddedCount)
	require.Zero(t, report.AppliedCount)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCheckMigrationPreflightFS_IsReadOnlyAndPropagatesReadFailures(t *testing.T) {
	t.Run("database query", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
			WillReturnError(errors.New("permission denied"))

		_, err = checkMigrationPreflightFS(context.Background(), db, fstest.MapFS{})
		require.ErrorContains(t, err, "read schema_migrations")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("migration file", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		_, err = checkMigrationPreflightFS(context.Background(), db, fstest.MapFS{
			"001_bad.sql": &fstest.MapFile{Mode: fs.ModeDir},
		})
		require.ErrorContains(t, err, "read migration 001_bad.sql")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCheckMigrationPreflightFS_RejectsNilQueryer(t *testing.T) {
	_, err := checkMigrationPreflightFS(context.Background(), nil, fstest.MapFS{})
	require.ErrorContains(t, err, "nil migration queryer")
}

// 官方 246 插在已执行的定制 246 与 247-257 之间。迁移执行器逐文件判断是否执行过，启动时会补跑它；
// 预检把这种已登记的同编号插队文件判为 pending 并单独标注乱序补跑，不算缺失。
func TestCheckMigrationPreflightFS_AllowsRegisteredSameNumberOutOfOrderMigration(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	fsys := fstest.MapFS{
		"245_base.sql":         &fstest.MapFile{Data: []byte("SELECT 245;")},
		"246_custom.sql":       &fstest.MapFile{Data: []byte("SELECT 246;")},
		"246_upstream.sql":     &fstest.MapFile{Data: []byte("SELECT 'upstream';")},
		"247_custom.sql":       &fstest.MapFile{Data: []byte("SELECT 247;")},
		"248_pending.sql":      &fstest.MapFile{Data: []byte("SELECT 248;")},
		"249_unregistered.sql": &fstest.MapFile{Data: []byte("SELECT 249;")},
	}
	withOutOfOrderMigrations(t, "246_upstream.sql")

	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename", "checksum"}).
			AddRow("245_base.sql", migrationChecksum("SELECT 245;")).
			AddRow("246_custom.sql", migrationChecksum("SELECT 246;")).
			AddRow("247_custom.sql", migrationChecksum("SELECT 247;")))

	report, err := checkMigrationPreflightFS(context.Background(), db, fsys)
	require.NoError(t, err)
	require.True(t, report.Valid())
	require.Empty(t, report.Missing)
	require.Equal(t, []string{"246_upstream.sql", "248_pending.sql", "249_unregistered.sql"}, report.Pending)
	require.Equal(t, []string{"246_upstream.sql"}, report.OutOfOrderPending)
	require.NoError(t, mock.ExpectationsWereMet())
}

// 放行只针对登记过且与已执行迁移同编号的文件：真正缺失的迁移、未登记的插队文件、
// 登记了但编号没有任何已执行同伴的文件，仍然判为 missing。
func TestCheckMigrationPreflightFS_OutOfOrderAllowanceDoesNotHideRealGaps(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	fsys := fstest.MapFS{
		"245_base.sql":         &fstest.MapFile{Data: []byte("SELECT 245;")},
		"245_unregistered.sql": &fstest.MapFile{Data: []byte("SELECT 'u';")},
		"246_lonely.sql":       &fstest.MapFile{Data: []byte("SELECT 'lonely';")},
		"247_custom.sql":       &fstest.MapFile{Data: []byte("SELECT 247;")},
	}
	withOutOfOrderMigrations(t, "246_lonely.sql")

	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename", "checksum"}).
			AddRow("245_base.sql", migrationChecksum("SELECT 245;")).
			AddRow("247_custom.sql", migrationChecksum("SELECT 247;")))

	report, err := checkMigrationPreflightFS(context.Background(), db, fsys)
	require.NoError(t, err)
	require.False(t, report.Valid())
	require.Equal(t, []string{"245_unregistered.sql", "246_lonely.sql"}, report.Missing)
	require.Empty(t, report.Pending)
	require.Empty(t, report.OutOfOrderPending)
	require.NoError(t, mock.ExpectationsWereMet())
}

// 登记的插队文件一旦执行过，就和普通已执行迁移一样做校验和比对，不能借放行掩盖篡改。
func TestCheckMigrationPreflightFS_OutOfOrderMigrationStillChecksChecksum(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	fsys := fstest.MapFS{
		"246_custom.sql":   &fstest.MapFile{Data: []byte("SELECT 246;")},
		"246_upstream.sql": &fstest.MapFile{Data: []byte("SELECT 'upstream';")},
		"247_custom.sql":   &fstest.MapFile{Data: []byte("SELECT 247;")},
	}
	withOutOfOrderMigrations(t, "246_upstream.sql")

	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename", "checksum"}).
			AddRow("246_custom.sql", migrationChecksum("SELECT 246;")).
			AddRow("246_upstream.sql", "tampered").
			AddRow("247_custom.sql", migrationChecksum("SELECT 247;")))

	report, err := checkMigrationPreflightFS(context.Background(), db, fsys)
	require.NoError(t, err)
	require.False(t, report.Valid())
	require.Empty(t, report.Pending)
	require.Empty(t, report.OutOfOrderPending)
	require.Len(t, report.ChecksumMismatches, 1)
	require.Equal(t, "246_upstream.sql", report.ChecksumMismatches[0].Filename)
	require.NoError(t, mock.ExpectationsWereMet())
}

// 真实迁移集：已从原 main 执行到 257（含定制 246）的库还需官方 246 和新 258；
// 生产 e5ab7e4f4 停在定制 246，官方 246 与 247-258 都是正常的后缀 pending。
// Applied after the 251/262 pair; databases older than it report it as pending.
const groupUsageRollupSingleBumpMigration = "263_group_usage_rollup_single_bump.sql"

// 官方 v0.2.23 的 252 按完整文件名排在定制 252_admin_access_tokens 之后、定制 253-263 之前；
// v0.2.23 之前的库都没有执行过它，下面的旧历史 fixture 一律不把它记为已执行。
const channelPricingUltrafastMultiplierMigration = "252_channel_pricing_ultrafast_multiplier.sql"

// 官方 v0.2.23 SQL（blob ad6f4ec59a98ed5decb34435703b492579eb7f6d）去首尾空白后的 sha256，
// 即执行器写入 schema_migrations 的 checksum。
const channelPricingUltrafastMultiplierChecksum = "458752b3523254ee60ab4a821261ab64df9216a6f208c1960e7b816f8c7cfd1d"

func TestCheckMigrationPreflight_UpstreamGeminiImage246OnUpgradedDatabases(t *testing.T) {
	embedded, err := loadEmbeddedMigrationChecksums(migrations.FS)
	require.NoError(t, err)
	forkSuffix, err := fs.Glob(migrations.FS, "fork_*.sql")
	require.NoError(t, err)
	const upstream246 = "246_enable_gemini_image_generation_groups.sql"
	const custom246 = "246_dashboard_hourly_invalidation.sql"

	appliedUpTo := func(last string, skip string) *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"filename", "checksum"})
		for _, item := range embedded {
			if item.filename != skip && item.filename != "251_group_force_openai_ultrafast.sql" && item.filename != groupUsageRollupUpstreamMigration && item.filename != channelPricingUltrafastMultiplierMigration {
				rows.AddRow(item.filename, item.checksum)
			}
			if item.filename == last {
				break
			}
		}
		return rows
	}

	t.Run("database migrated by the previous main", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
			WillReturnRows(appliedUpTo("257_push_notifications.sql", upstream246))

		report, err := CheckMigrationPreflight(context.Background(), db)
		require.NoError(t, err)
		require.True(t, report.Valid())
		require.Empty(t, report.Missing)
		require.Equal(t, append([]string{upstream246, "251_group_force_openai_ultrafast.sql", groupUsageRollupUpstreamMigration, channelPricingUltrafastMultiplierMigration, "258_group_usage_rollup_optimistic.sql", "259_usage_log_billing_details.sql", "260_account_dispatch_policy.sql", "261_revoke_stale_member_dispatch_grants.sql", groupUsageRollupCompatibilityMigration, groupUsageRollupSingleBumpMigration}, forkSuffix...), report.Pending)
		require.Equal(t, []string{upstream246, "251_group_force_openai_ultrafast.sql", groupUsageRollupUpstreamMigration, channelPricingUltrafastMultiplierMigration}, report.OutOfOrderPending)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("production database at e5ab7e4f4", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).
			WillReturnRows(appliedUpTo(custom246, ""))

		report, err := CheckMigrationPreflight(context.Background(), db)
		require.NoError(t, err)
		require.True(t, report.Valid())
		require.Empty(t, report.Missing)
		require.Empty(t, report.OutOfOrderPending)
		require.Equal(t, append([]string{
			upstream246,
			"247_restore_ops_alert_silences.sql",
			"247_scoped_admin_api_keys.sql",
			"248_group_image_count_billing.sql",
			"248_redeem_code_batches.sql",
			"249_add_usage_logs_api_key_cost_index_notx.sql",
			"249_admin_user_adjustments_request_id_index.sql",
			"249_mcp_oauth.sql",
			"250_add_account_error_at.sql",
			"250_openai_cache_write_ttl.sql",
			"251_add_account_config_version.sql",
			"251_group_force_openai_ultrafast.sql",
			groupUsageRollupUpstreamMigration,
			"252_admin_access_tokens.sql",
			channelPricingUltrafastMultiplierMigration,
			"253_ops_alert_event_rule_snapshot.sql",
			"254_add_scheduled_test_result_upstream_status.sql",
			"255_account_test_runs.sql",
			"256_admin_user_adjustments_redeem_code_id.sql",
			"257_push_notifications.sql",
			"258_group_usage_rollup_optimistic.sql",
			"259_usage_log_billing_details.sql",
			"260_account_dispatch_policy.sql",
			"261_revoke_stale_member_dispatch_grants.sql",
			groupUsageRollupCompatibilityMigration,
			groupUsageRollupSingleBumpMigration,
		}, forkSuffix...), report.Pending)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func withOutOfOrderMigrations(t *testing.T, names ...string) {
	t.Helper()
	previous := outOfOrderMigrationAllowlist
	allowlist := make(map[string]struct{}, len(names))
	for _, name := range names {
		allowlist[name] = struct{}{}
	}
	outOfOrderMigrationAllowlist = allowlist
	t.Cleanup(func() { outOfOrderMigrationAllowlist = previous })
}

func TestCheckMigrationPreflight_UpstreamV0220OnCustom258(t *testing.T) {
	embedded, err := loadEmbeddedMigrationChecksums(migrations.FS)
	require.NoError(t, err)
	pending := []string{"247_scoped_admin_api_keys.sql", "248_group_image_count_billing.sql", "249_add_usage_logs_api_key_cost_index_notx.sql", "249_mcp_oauth.sql", "250_openai_cache_write_ttl.sql", "251_group_force_openai_ultrafast.sql", groupUsageRollupUpstreamMigration, channelPricingUltrafastMultiplierMigration, "259_usage_log_billing_details.sql", "260_account_dispatch_policy.sql", "261_revoke_stale_member_dispatch_grants.sql", groupUsageRollupCompatibilityMigration, groupUsageRollupSingleBumpMigration}
	missing := map[string]bool{}
	for _, name := range pending {
		missing[name] = true
	}
	rows := sqlmock.NewRows([]string{"filename", "checksum"})
	for _, item := range embedded {
		if !missing[item.filename] {
			rows.AddRow(item.filename, item.checksum)
		}
	}
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).WillReturnRows(rows)
	report, err := CheckMigrationPreflight(context.Background(), db)
	require.NoError(t, err)
	require.True(t, report.Valid())
	require.Empty(t, report.Missing)
	require.Equal(t, pending, report.Pending)
	require.Equal(t, pending[:8], report.OutOfOrderPending)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCheckMigrationPreflight_UpstreamV0221OnCustom259(t *testing.T) {
	embedded, err := loadEmbeddedMigrationChecksums(migrations.FS)
	require.NoError(t, err)
	pending := []string{"249_add_usage_logs_api_key_cost_index_notx.sql", "250_openai_cache_write_ttl.sql"}
	for _, appliedNew := range []int{0, 1, 2} {
		t.Run(pendingStateName(appliedNew), func(t *testing.T) {
			rows := sqlmock.NewRows([]string{"filename", "checksum"})
			for _, item := range embedded {
				unapplied := item.filename == "251_group_force_openai_ultrafast.sql" || item.filename == groupUsageRollupUpstreamMigration || item.filename == channelPricingUltrafastMultiplierMigration || item.filename == "260_account_dispatch_policy.sql" || item.filename == "261_revoke_stale_member_dispatch_grants.sql" || item.filename == groupUsageRollupCompatibilityMigration || item.filename == groupUsageRollupSingleBumpMigration
				for _, name := range pending[appliedNew:] {
					unapplied = unapplied || item.filename == name
				}
				if !unapplied {
					rows.AddRow(item.filename, item.checksum)
				}
			}
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).WillReturnRows(rows)
			report, err := CheckMigrationPreflight(context.Background(), db)
			require.NoError(t, err)
			require.True(t, report.Valid())
			require.Empty(t, report.Missing)
			require.Empty(t, report.ChecksumMismatches)
			expectedPending := append(append([]string(nil), pending[appliedNew:]...), "251_group_force_openai_ultrafast.sql", groupUsageRollupUpstreamMigration, channelPricingUltrafastMultiplierMigration, "260_account_dispatch_policy.sql", "261_revoke_stale_member_dispatch_grants.sql", groupUsageRollupCompatibilityMigration, groupUsageRollupSingleBumpMigration)
			require.Equal(t, expectedPending, report.Pending)
			require.Equal(t, append(append([]string(nil), pending[appliedNew:]...), "251_group_force_openai_ultrafast.sql", groupUsageRollupUpstreamMigration, channelPricingUltrafastMultiplierMigration), report.OutOfOrderPending)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func pendingStateName(applied int) string {
	return []string{"before_upgrade", "after_index_before_ttl", "after_upgrade"}[applied]
}

func TestCheckMigrationPreflight_V0222RollupMigrationStates(t *testing.T) {
	embedded, err := loadEmbeddedMigrationChecksums(migrations.FS)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		missing []string
		valid   bool
	}{
		{"custom261", []string{"251_group_force_openai_ultrafast.sql", groupUsageRollupUpstreamMigration, groupUsageRollupCompatibilityMigration, groupUsageRollupSingleBumpMigration}, true},
		{"official251_applied", []string{groupUsageRollupCompatibilityMigration, groupUsageRollupSingleBumpMigration}, true},
		{"single_bump_pending", []string{groupUsageRollupSingleBumpMigration}, true},
		{"complete", nil, true},
		{"compatibility_without_upstream", []string{groupUsageRollupUpstreamMigration}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := sqlmock.NewRows([]string{"filename", "checksum"})
			for _, item := range embedded {
				// v0.2.22 库都早于官方 v0.2.23 的 252。
				skip := item.filename == channelPricingUltrafastMultiplierMigration
				for _, name := range tc.missing {
					skip = skip || name == item.filename
				}
				if !skip {
					rows.AddRow(item.filename, item.checksum)
				}
			}
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).WillReturnRows(rows)
			report, err := CheckMigrationPreflight(context.Background(), db)
			require.NoError(t, err)
			require.Equal(t, tc.valid, report.Valid())
			require.Contains(t, report.OutOfOrderPending, channelPricingUltrafastMultiplierMigration)
			if tc.valid {
				require.ElementsMatch(t, append(append([]string(nil), tc.missing...), channelPricingUltrafastMultiplierMigration), report.Pending)
			} else {
				require.Equal(t, tc.missing, report.Missing)
				require.Equal(t, []string{channelPricingUltrafastMultiplierMigration}, report.Pending)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// 已执行到定制 263 的魔改库缺官方 v0.2.23 的 252：执行器按完整文件名逐个判断，启动时会补跑它；
// 预检把它判为乱序 pending，补跑后与普通已执行迁移一样按文件名与 checksum 校验。
// 同编号的定制 252 也缺失时属于迁移历史缺口，仍报 missing。
func TestCheckMigrationPreflight_UpstreamV0223ChannelPricingOnCustom263(t *testing.T) {
	embedded, err := loadEmbeddedMigrationChecksums(migrations.FS)
	require.NoError(t, err)

	preflight := func(t *testing.T, recorded func(filename, checksum string) (string, bool)) MigrationPreflightReport {
		t.Helper()
		rows := sqlmock.NewRows([]string{"filename", "checksum"})
		for _, item := range embedded {
			if checksum, ok := recorded(item.filename, item.checksum); ok {
				rows.AddRow(item.filename, checksum)
			}
		}
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		mock.ExpectQuery(`SELECT filename, checksum FROM schema_migrations ORDER BY filename`).WillReturnRows(rows)
		report, err := CheckMigrationPreflight(context.Background(), db)
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
		return report
	}
	without := func(names ...string) func(string, string) (string, bool) {
		return func(filename, checksum string) (string, bool) {
			for _, name := range names {
				if filename == name {
					return "", false
				}
			}
			return checksum, true
		}
	}

	t.Run("custom263_before_upgrade", func(t *testing.T) {
		report := preflight(t, without(channelPricingUltrafastMultiplierMigration))
		require.True(t, report.Valid())
		require.Equal(t, report.EmbeddedCount-1, report.AppliedCount)
		require.Contains(t, migrationChecksumFilenames(report.Checksums), groupUsageRollupSingleBumpMigration)
		require.Empty(t, report.Missing)
		require.Empty(t, report.ChecksumMismatches)
		require.Equal(t, []string{channelPricingUltrafastMultiplierMigration}, report.Pending)
		require.Equal(t, []string{channelPricingUltrafastMultiplierMigration}, report.OutOfOrderPending)
	})

	t.Run("after_upgrade", func(t *testing.T) {
		report := preflight(t, without())
		require.True(t, report.Valid())
		require.Empty(t, report.Missing)
		require.Empty(t, report.Pending)
		require.Empty(t, report.OutOfOrderPending)
		require.Contains(t, report.Checksums, MigrationChecksumResult{
			Filename:         channelPricingUltrafastMultiplierMigration,
			DatabaseChecksum: channelPricingUltrafastMultiplierChecksum,
			FileChecksum:     channelPricingUltrafastMultiplierChecksum,
			Status:           MigrationChecksumExact,
		})
	})

	t.Run("recorded_with_other_checksum", func(t *testing.T) {
		report := preflight(t, func(filename, checksum string) (string, bool) {
			if filename == channelPricingUltrafastMultiplierMigration {
				return "tampered", true
			}
			return checksum, true
		})
		require.False(t, report.Valid())
		require.Empty(t, report.Pending)
		require.Empty(t, report.OutOfOrderPending)
		require.Equal(t, []MigrationChecksumResult{{
			Filename:         channelPricingUltrafastMultiplierMigration,
			DatabaseChecksum: "tampered",
			FileChecksum:     channelPricingUltrafastMultiplierChecksum,
			Status:           MigrationChecksumMismatch,
		}}, report.ChecksumMismatches)
	})

	t.Run("both_252_missing", func(t *testing.T) {
		report := preflight(t, without("252_admin_access_tokens.sql", channelPricingUltrafastMultiplierMigration))
		require.False(t, report.Valid())
		require.Equal(t, []string{"252_admin_access_tokens.sql", channelPricingUltrafastMultiplierMigration}, report.Missing)
		require.Empty(t, report.Pending)
		require.Empty(t, report.OutOfOrderPending)
	})
}

func migrationChecksumFilenames(results []MigrationChecksumResult) []string {
	names := make([]string, 0, len(results))
	for _, result := range results {
		names = append(names, result.Filename)
	}
	return names
}

func TestForkMigrationPreflightTracksIndependentSuffixes(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	files := fstest.MapFS{}
	for _, name := range []string{"263_x.sql", "264_x.sql", "fork_0001_x.sql", "fork_0002_x.sql", "fork_0003_x.sql"} {
		files[name] = &fstest.MapFile{Data: []byte("SELECT 1")}
	}
	rows := sqlmock.NewRows([]string{"filename", "checksum"})
	for _, name := range []string{"263_x.sql", "fork_0001_x.sql", "fork_0003_x.sql"} {
		rows.AddRow(name, migrationChecksum("SELECT 1"))
	}
	mock.ExpectQuery("SELECT filename, checksum").WillReturnRows(rows)
	report, err := checkMigrationPreflightFS(context.Background(), db, files)
	require.NoError(t, err)
	require.Equal(t, []string{"264_x.sql"}, report.Pending)
	require.Equal(t, []string{"fork_0002_x.sql"}, report.Missing)
}
