package edge

import (
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// A certificate and a database can contain bytes that SQLite text cannot hold. The result
// of the check must be stored all the same, with its alert.
func TestEdgeRecordingStoresStrangeText(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Microsecond)
	t.Run("certificate issuer", func(t *testing.T) {
		s, _ := setupEdgeDeliveryStore(t)
		c, a := certAssignment()
		result := certResult(5, at.AddDate(0, 0, 5))
		result.Metadata["tls_issuer"] = "CN=Phoenix\x00CA"
		if _, err := services.NewEdgeRecordingService(s, s, nil).Record(t.Context(), c, a, result, at); err != nil {
			t.Fatal(err)
		}
		if got := certString(t, s, "SELECT cert_issuer FROM edge_delivery_outbox WHERE event_kind = ?", domain.DeliveryEventCertificateExpiry); got != "CN=Phoenix\uFFFDCA" {
			t.Fatalf("issuer of the alert: %q", got)
		}
	})
	t.Run("capacity message", func(t *testing.T) {
		s, _ := setupEdgeDeliveryStore(t)
		c, a := capacityAssignment(true)
		result := capacityResult(domain.ConditionStateWarning, 84)
		result.Conditions[0].Message = "a\x00b\xff"
		for n := range 2 { // The second sample raises the alert.
			if _, err := services.NewEdgeRecordingService(s, s, nil).Record(t.Context(), c, a, result, at.Add(time.Duration(n)*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		if got := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE event_kind = 'capacity_condition'"); got != 1 {
			t.Fatalf("%d capacity alerts, want one", got)
		}
	})
}
