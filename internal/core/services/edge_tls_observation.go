package services

import (
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func edgeTLSObservation(metadata map[string]string, at time.Time) *domain.TLSObservation {
	notAfter, days, issuer, ok := parseCertMetadata(metadata, at)
	if !ok {
		return nil
	}
	// Only the protocol's three public certificate fields leave the checker.
	// A strange or long issuer must not fail the availability observation.
	issuer = domain.StorableText(issuer, 256)
	evidence := &domain.TLSObservation{NotAfter: notAfter.UTC(), DaysRemaining: int64(days), Issuer: issuer}
	if !domain.ValidTLSObservation(evidence) {
		return nil
	}
	return evidence
}
