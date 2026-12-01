package cmd

import (
	"context"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/mcphealth"
)

// modelCheckTimeout bounds one model health check run. The monitor's own
// probe deadline (ctx) still applies.
const modelCheckTimeout = 30 * time.Second

// modelCheckDetailMax caps the failure detail shown on the dashboard.
const modelCheckDetailMax = 300

// modelCheck is a health check that runs one tiny prompt on model, so a
// CLI that cannot run the model (e.g. "requires a newer CLI version") shows
// red before a real run fails.
func modelCheck(p agent.Provider, model string) mcphealth.CheckFunc {
	return func(ctx context.Context) (bool, string) {
		_, err := p.Run(ctx, agent.RunOpts{
			Prompt:      "Reply with exactly: ok",
			Model:       model,
			Timeout:     modelCheckTimeout,
			Permissions: agent.PermissionNone,
		})
		if err == nil {
			return true, ""
		}
		detail := strings.TrimSpace(err.Error())
		if r := []rune(detail); len(r) > modelCheckDetailMax {
			detail = string(r[:modelCheckDetailMax])
		}
		return false, detail
	}
}
