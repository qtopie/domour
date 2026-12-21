package security

import "context"

// Identity carries the verified multi-tenant user and family identifiers across
// the domour cognitive engine without creating a dependency on any specific host.
type Identity struct {
	UserID   string
	FamilyID string
}

type identityCtxKey struct{}

// WithIdentity attaches a user/family identity to ctx.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityCtxKey{}, id)
}

// IdentityFromContext extracts Identity from ctx, if present.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	if ctx == nil {
		return Identity{}, false
	}
	id, ok := ctx.Value(identityCtxKey{}).(Identity)
	return id, ok && (id.UserID != "" || id.FamilyID != "")
}
