package adminaccess

import "context"

type readOnlyMachineCredentialKey struct{}

// WithReadOnlyMachineCredential records the scope of an authenticated machine credential.
func WithReadOnlyMachineCredential(ctx context.Context, readOnly bool) context.Context {
	return context.WithValue(ctx, readOnlyMachineCredentialKey{}, readOnly)
}

// IsReadOnlyMachineCredential reports whether authentication restricted the machine credential to reads.
func IsReadOnlyMachineCredential(ctx context.Context) bool {
	readOnly, _ := ctx.Value(readOnlyMachineCredentialKey{}).(bool)
	return readOnly
}
