package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"fmt"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	dbaccountgroup "github.com/Wei-Shaw/sub2api/ent/accountgroup"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// ListIDsByWorkspace 返回工作区名下全部账号 ID，用于收窄用量统计。
//
// 返回空切片（非错误）表示该工作区确实没有账号，调用方须据此让用量查询
// 返回零结果，而不是退化为全量可见。
func (r *accountRepository) ListIDsByWorkspace(ctx context.Context, workspaceID int64) ([]int64, error) {
	return r.client.Account.Query().
		Where(dbaccount.WorkspaceIDEQ(workspaceID)).
		IDs(ctx)
}

// GetByIDScoped 按调用者作用域取单个账号，越权 ID 一律返回
// ErrAccountNotFound，不泄露他区资源的存在性。
//
// 与 GetByID 分开而不是就地收窄，是因为 GetByID 同时服务于网关调度
// (gateway_scheduling.go)、令牌刷新与后台巡检等链路 —— 那些 context
// 不经过管理端中间件，就地收窄会让它们全部退化成 workspace_id = 0
// 而查不到账号，等同于打死线上转发。管理端写入口显式改用本方法。
func (r *accountRepository) GetByIDScoped(ctx context.Context, id int64) (*service.Account, error) {
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.GetByIDScoped(ctx, id)
	}
	q := r.client.Account.Query().Where(dbaccount.IDEQ(id))
	if workspaceID := service.ScopeFromContextOrDeny(ctx).WorkspaceFilter(); workspaceID != nil {
		q = q.Where(dbaccount.WorkspaceIDEQ(*workspaceID))
	}

	m, err := q.Only(ctx)
	if err != nil {
		return nil, translatePersistenceError(err, service.ErrAccountNotFound, nil)
	}

	accounts, err := r.accountsToService(ctx, []*dbent.Account{m})
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, service.ErrAccountNotFound
	}
	return &accounts[0], nil
}

// Read the security-sensitive fields in the write transaction. An admin may have
// installed a template since the caller validated its original snapshot.
func lockedIdentityHeaderAccounts(ctx context.Context, client *dbent.Client, ids []int64) ([]*dbent.Account, error) {
	return client.Account.Query().Where(dbaccount.IDIn(ids...)).Order(dbaccount.ByID()).
		Select(dbaccount.FieldPlatform, dbaccount.FieldType, dbaccount.FieldCredentials, dbaccount.FieldProxyID, dbaccount.FieldWorkspaceID).
		ForUpdate().All(ctx)
}

// replayAccountPatchOnLockedRow locks the account row, enforces the PATCH
// If-Match version and rebases the edit onto the row's current state: edited
// credentials / extra keys are replayed over the current maps, and runtime
// columns (status unless the patch sets it, rate limits, overload, session
// window, last use) keep their current values. Writes that landed after the edit
// was computed -- token refreshes, model rate limits, an account entering
// error -- are therefore not rolled back.
func replayAccountPatchOnLockedRow(ctx context.Context, client *dbent.Client, account *service.Account, base *service.AccountPatchBase) error {
	rows, err := client.QueryContext(ctx, `
		SELECT config_version, COALESCE(credentials, '{}'::jsonb), COALESCE(extra, '{}'::jsonb),
			status, COALESCE(error_message, ''), error_at, schedulable,
			last_used_at, rate_limited_at, rate_limit_reset_at, overload_until,
			session_window_start, session_window_end, COALESCE(session_window_status, '')
		FROM accounts
		WHERE id = $1 AND deleted_at IS NULL
		FOR NO KEY UPDATE
	`, account.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return service.ErrAccountNotFound
	}
	var (
		version            int64
		rawCredentials     []byte
		rawExtra           []byte
		status             string
		errorMessage       string
		errorAt            sql.NullTime
		schedulable        bool
		lastUsedAt         sql.NullTime
		rateLimitedAt      sql.NullTime
		rateLimitResetAt   sql.NullTime
		overloadUntil      sql.NullTime
		sessionWindowStart sql.NullTime
		sessionWindowEnd   sql.NullTime
		sessionWindowState string
	)
	if err := rows.Scan(
		&version, &rawCredentials, &rawExtra,
		&status, &errorMessage, &errorAt, &schedulable,
		&lastUsedAt, &rateLimitedAt, &rateLimitResetAt, &overloadUntil,
		&sessionWindowStart, &sessionWindowEnd, &sessionWindowState,
	); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if base.ExpectedConfigVersion != nil && *base.ExpectedConfigVersion != version {
		return service.ErrAccountVersionConflict(version)
	}
	var currentCredentials, currentExtra map[string]any
	if err := json.Unmarshal(rawCredentials, &currentCredentials); err != nil {
		return err
	}
	if err := json.Unmarshal(rawExtra, &currentExtra); err != nil {
		return err
	}
	account.Credentials = service.ApplyAccountMapDiff(currentCredentials, base.Credentials, account.Credentials)
	account.Extra = service.ApplyAccountMapDiff(currentExtra, base.Extra, account.Extra)
	if !base.StatusEdited {
		account.Status = status
		account.ErrorMessage = errorMessage
		account.ErrorAt = batchImageNullTimePtr(errorAt)
	}
	account.Schedulable = schedulable
	account.LastUsedAt = batchImageNullTimePtr(lastUsedAt)
	account.RateLimitedAt = batchImageNullTimePtr(rateLimitedAt)
	account.RateLimitResetAt = batchImageNullTimePtr(rateLimitResetAt)
	account.OverloadUntil = batchImageNullTimePtr(overloadUntil)
	account.SessionWindowStart = batchImageNullTimePtr(sessionWindowStart)
	account.SessionWindowEnd = batchImageNullTimePtr(sessionWindowEnd)
	account.SessionWindowStatus = sessionWindowState
	return nil
}

// HasGroupAlignmentCandidate checks current group membership without loading
// account rows or credentials. Explicit grants are evaluated by the gateway.
func (r *accountRepository) HasGroupAlignmentCandidate(ctx context.Context, accountTypes []string, ids []int64, groupID *int64, allGroups bool, platform string, mixedOnly bool) (bool, error) {
	query := r.client.Account.Query().Where(dbaccount.IDIn(ids...), dbaccount.DeletedAtIsNil(),
		dbaccount.PlatformEQ(platform), dbaccount.TypeIn(accountTypes...),
		dbaccount.StatusEQ(service.StatusActive), dbaccount.SchedulableEQ(true),
		dbaccount.DispatchScopeNEQ(service.DispatchScopeAuthorizedOnly))
	if mixedOnly {
		query.Where(func(s *entsql.Selector) {
			s.Where(sqljson.ValueContains(dbaccount.FieldExtra, map[string]bool{"mixed_scheduling": true}))
		})
	}
	if !allGroups {
		if groupID == nil {
			query.Where(dbaccount.Not(dbaccount.HasAccountGroups()))
		} else {
			query.Where(dbaccount.HasAccountGroupsWith(dbaccountgroup.GroupIDEQ(*groupID)))
		}
	}
	return query.Exist(ctx)
}

// ListSchedulableCapacityByGroupIDsScoped 只统计归属指定工作区的账号容量。
//
// 共享分组的容量（并发/会话/RPM）是运营数据：行级过滤让 vendor 看得到
// 该分组，却拦不住行内容量是各家合计 —— 由此可推算别家的账号规模。
func (r *accountRepository) ListSchedulableCapacityByGroupIDsScoped(
	ctx context.Context,
	groupIDs []int64,
	workspaceID int64,
) ([]service.GroupAccountCapacityRow, error) {
	if workspaceID <= 0 {
		// 不接受非正数悄悄退化成全站：调用方本意是收窄，
		// 静默放开会把泄露伪装成正常返回。
		return nil, fmt.Errorf("scoped capacity query requires a positive workspace id, got %d", workspaceID)
	}
	return r.listSchedulableCapacityByGroupIDs(ctx, groupIDs, workspaceID)
}
