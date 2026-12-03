package netguard

import "context"

type policyKey struct{}
type workspaceIDKey struct{}

type accountWorkspace struct {
	accountID   int64
	workspaceID int64
}

// WithPublicOnly carries account ownership through background callbacks and
// auxiliary HTTP clients which do not receive an account object.
func WithPublicOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, policyKey{}, PublicOnly)
}

// WithWorkspaceID associates an ownership hint with the account being dialed.
// A zero workspace needs a database lookup. Binding the hint to the account
// prevents a retry or credential switch from inheriting another owner's access.
func WithWorkspaceID(ctx context.Context, accountID, workspaceID int64) context.Context {
	return context.WithValue(ctx, workspaceIDKey{}, accountWorkspace{accountID: accountID, workspaceID: workspaceID})
}

// WorkspaceIDFromContext returns only confirmed ownership for this account.
func WorkspaceIDFromContext(ctx context.Context, accountID int64) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	ws, ok := ctx.Value(workspaceIDKey{}).(accountWorkspace)
	if !ok || ws.accountID != accountID || ws.workspaceID <= 0 {
		return 0, false
	}
	return ws.workspaceID, true
}

// PublicOnlyRequired reports an explicit restriction, which also applies when
// the account's workspace can be resolved by the HTTP repository.
func PublicOnlyRequired(ctx context.Context) bool {
	return ctx != nil && ctx.Value(policyKey{}) == PublicOnly
}

// FromContext selects policy for clients without an ownership lookup.
func FromContext(ctx context.Context) Policy {
	if PublicOnlyRequired(ctx) {
		return PublicOnly
	}
	if ctx != nil {
		if ws, ok := ctx.Value(workspaceIDKey{}).(accountWorkspace); ok && ws.workspaceID <= 0 {
			return PublicOnly
		}
	}
	return MetadataOnly
}
