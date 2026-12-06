package ports

import "context"

// ExtensionLaunchStore persists one-use browser grants shared by all hub replicas.
// The store serializes current-user authorization and ticket consumption.
type ExtensionLaunchStore interface {
	IssueLaunchTicket(ctx context.Context, digest, extensionID, destination string, userID int64) error
	RedeemLaunchTicket(ctx context.Context, digest, extensionID, destination string) (int64, error)
}
