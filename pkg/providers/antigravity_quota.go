package providers

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// antigravityQuotaEvidence is advisory evidence from fetchAvailableModels for
// one model in the requested project. RemainingFraction is a dimensionless
// fraction in [0,1], not tokens, RPM, money or an admission decision. Nil fields
// are unknown; an observed zero is distinct from an absent fraction.
//
// The undocumented upstream shape is not a guaranteed allowance contract.
// ObservedAt records local receipt time, not a freshness guarantee or upstream
// measurement time. No cache, persistence or cross-account aggregation is used.
type antigravityQuotaEvidence struct {
	ProjectID         string
	Model             string
	ObservedAt        time.Time
	RemainingFraction *float64
	ResetAt           *time.Time
}

// readQuota reuses the existing model control-plane request, without project
// discovery, refresh or retries. Collection failure means unknown evidence,
// never an error for catalog/inference. This optional reader is not called by
// those operations. The optional AntigravityVertical.Allowance operation is its
// only production caller and never makes collection an inference dependency.
func (t antigravityTransport) readQuota(ctx context.Context, token, projectID string) []antigravityQuotaEvidence {
	if ctx.Err() != nil || strings.TrimSpace(token) == "" || strings.TrimSpace(projectID) == "" {
		return nil
	}
	raw, _, err := t.catalog(ctx, token, projectID)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	return parseAntigravityQuota(raw, projectID, time.Now().UTC())
}

// parseAntigravityQuota can also consume a catalog response already fetched by
// its owner, with no extra request. Decode optional fields separately so a bad
// model/field cannot erase valid siblings or affect the catalog decoder. Only
// quotaInfo.remainingFraction and quotaInfo.resetTime are recognized. A reset
// at or before receipt is stale and the row is omitted; no TTL is invented for
// observations whose reset is unknown.
func parseAntigravityQuota(raw []byte, projectID string, observedAt time.Time) []antigravityQuotaEvidence {
	if strings.TrimSpace(projectID) == "" || observedAt.IsZero() {
		return nil
	}
	var catalog struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if json.Unmarshal(raw, &catalog) != nil {
		return nil
	}
	ids := make([]string, 0, len(catalog.Models))
	for id := range catalog.Models {
		if strings.TrimSpace(id) != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var evidence []antigravityQuotaEvidence
	for _, id := range ids {
		var model struct {
			QuotaInfo map[string]json.RawMessage `json:"quotaInfo"`
		}
		if json.Unmarshal(catalog.Models[id], &model) != nil {
			continue
		}
		row := antigravityQuotaEvidence{ProjectID: projectID, Model: id, ObservedAt: observedAt.UTC()}
		var fraction *float64
		value := model.QuotaInfo["remainingFraction"]
		if json.Unmarshal(value, &fraction) == nil && fraction != nil && *fraction >= 0 && *fraction <= 1 {
			// Float underflow must not turn a nonzero observation into zero.
			mantissa, _, _ := strings.Cut(strings.ToLower(string(value)), "e")
			if *fraction != 0 || !strings.ContainsAny(mantissa, "123456789") {
				row.RemainingFraction = fraction
			}
		}
		var reset string
		if json.Unmarshal(model.QuotaInfo["resetTime"], &reset) == nil {
			if parsed, err := time.Parse(time.RFC3339Nano, reset); err == nil {
				if !parsed.After(observedAt) {
					continue
				}
				utc := parsed.UTC()
				row.ResetAt = &utc
			}
		}
		if row.RemainingFraction != nil || row.ResetAt != nil {
			evidence = append(evidence, row)
		}
	}
	return evidence
}
