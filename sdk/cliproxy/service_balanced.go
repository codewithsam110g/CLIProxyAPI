package cliproxy

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type balancedUsageSink struct{ manager *coreauth.Manager }

func (p balancedUsageSink) HandleUsage(ctx context.Context, r usage.Record) {
	if cap := observability.RequestCaptureFromContext(ctx); cap != nil && r.Detail.TokenBreakdown.Valid() {
		b := r.Detail.TokenBreakdown
		cap.SetUsage(
			b.Input.TotalTokens,
			b.Input.CacheReadTokens,
			b.Input.CacheWriteTokens,
			b.Output.TotalTokens,
			b.Output.ReasoningTokens,
			string(b.Quality),
		)
	}
	if router, ok := p.manager.Selector().(*coreauth.SessionBalancedSelector); ok {
		router.ObserveUsage(ctx, r)
	}
}
