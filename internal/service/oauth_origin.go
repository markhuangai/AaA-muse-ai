package service

import (
	"context"
	"log/slog"

	"github.com/markhuangai/AaA-muse-ai/internal/config"
)

// ConfiguredIssuer binds a new view to the reconciled snapshot, retaining the
// existing observer's pending invalidations and admission fence.
func (o *OAuth) ConfiguredIssuer(ctx context.Context, log *slog.Logger) (string, *OAuth, error) {
	snapshot, err := o.snapshot(ctx, log)
	if err != nil {
		return "", nil, err
	}
	origin := snapshot.config.MCPOAuth.Origin
	if origin == "" {
		return "", nil, nil
	}
	return origin, &OAuth{origin: origin, oauthObserver: o.oauthObserver}, nil
}

func (o *OAuth) EnableOrigin(ctx context.Context, file *config.ClientKeyFile, origin string) error {
	if o.origin != "" && o.origin != origin {
		return &config.ClientKeyError{Code: "client_key_conflict", Stage: "check_origin", Cause: "origin_conflict"}
	}
	return file.SaveOAuthOrigin(ctx, origin)
}
