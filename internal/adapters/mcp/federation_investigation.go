package mcp

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const investigationContextTool = "phoenix_investigate_monitor_with_extensions"

type investigationContextArgs struct {
	monitorWindowArgs
	ExtensionIDs []string `json:"extension_ids" jsonschema:"One or two distinct authorized catalog IDs for federated ECS or Kafka summaries. No destinations or tool names."`
}

type investigationContextView struct {
	Monitor    *services.Investigation `json:"monitor"`
	Extensions []extensionEvidence     `json:"extensions"`
}

type extensionEvidence struct {
	ExtensionID string        `json:"extension_id"`
	Status      string        `json:"status"`
	ECS         *ecsSummary   `json:"ecs,omitempty"`
	Kafka       *kafkaSummary `json:"kafka,omitempty"`
}

func (r *Reads) registerInvestigationContext(ctx context.Context, s *sdk.Server, p principal) {
	if r.Investigation == nil {
		return
	}
	for _, f := range []*federatedRead{r.Federation.ecs, r.Federation.kafka} {
		if f != nil && domain.APIKeyExtensionLevel(p.Key.Scopes, f.ID).AtLeast(domain.ExtensionRead) && f.authorized(ctx, r.Access, p) {
			readTool(s, investigationContextTool, "Read one monitor investigation plus one or two explicitly selected extension summaries. Each source has its own coverage and timestamps. This does not establish a dependency or a cause.",
				func(ctx context.Context, args investigationContextArgs) (*investigationContextView, error) {
					return r.investigateWithExtensions(ctx, p, args, time.Now())
				})
			return
		}
	}
}

func (r *Reads) investigateWithExtensions(ctx context.Context, p principal, args investigationContextArgs, now time.Time) (*investigationContextView, error) {
	if len(args.ExtensionIDs) < 1 || len(args.ExtensionIDs) > 2 {
		return nil, errInvalid
	}
	for i, id := range args.ExtensionIDs {
		if !domain.ValidExtensionID(id) || slices.Contains(args.ExtensionIDs[:i], id) {
			return nil, errInvalid
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	monitor, err := r.Investigation.Investigate(ctx, p.UserID, args.MonitorID, args.From, args.To, now)
	if err != nil {
		return nil, err
	}
	// Deny the entire request for a hidden, missing or disabled source before
	// dispatching any downstream call. The error must not reveal installation.
	targets := make([]*federatedRead, len(args.ExtensionIDs))
	for i, id := range args.ExtensionIDs {
		for _, f := range []*federatedRead{r.Federation.ecs, r.Federation.kafka} {
			if f != nil && f.ID == id {
				targets[i] = f
				break
			}
		}
		if targets[i] == nil || !targets[i].authorized(ctx, r.Access, p) {
			return nil, errHidden
		}
	}

	results := make([]extensionEvidence, len(targets))
	failures := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() {
			results[i], failures[i] = r.readExtensionEvidence(ctx, p, target)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Do not return evidence collected while waiting for a second source if
	// the monitor or any of the requested grants was revoked in the meantime.
	visible, err := r.Access.CanViewMonitor(ctx, p.UserID, args.MonitorID)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, errHidden
	}
	for i, target := range targets {
		if errors.Is(failures[i], errDenied) || !target.authorized(ctx, r.Access, p) {
			return nil, errHidden
		}
	}
	return &investigationContextView{Monitor: monitor, Extensions: results}, nil
}

func (r *Reads) readExtensionEvidence(ctx context.Context, p principal, target *federatedRead) (extensionEvidence, error) {
	result := extensionEvidence{ExtensionID: target.ID, Status: "available"}
	var err error
	switch target {
	case r.Federation.ecs:
		var data ecsSummary
		data, err = readFederatedSummary(ctx, target, r.Access, p, projectECSSummary)
		if err == nil {
			result.ECS = &data
		}
	case r.Federation.kafka:
		var data kafkaSummary
		data, err = readFederatedSummary(ctx, target, r.Access, p, projectKafkaSummary)
		if err == nil {
			result.Kafka = &data
		}
	default:
		err = errExtensionUnavailable
	}
	switch {
	case errors.Is(err, errExtensionTimeout):
		result.Status = "timed_out"
	case err != nil:
		result.Status = "unavailable"
	}
	return result, err
}
