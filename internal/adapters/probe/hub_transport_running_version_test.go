package probe

import (
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// TestRunningVersionReport proves the transport only forwards build identity the
// authenticated hello actually established. The hub DB write additionally
// requires the generation to match the lease and the stream to be the probe's
// active stream; this function decides whether there is anything to hand over at
// all, and reports absence (never a partial or sanitized guess) otherwise.
func TestRunningVersionReport(t *testing.T) {
	stream := "22222222-2222-4222-8222-222222222222"
	hello := Hello{SessionIdentity: SessionIdentity{HubID: "11111111-1111-4111-8111-111111111111", ProbeID: "33333333-3333-4333-8333-333333333333", StreamID: stream}, AgentVersion: "0.6.10"}

	if got := runningVersionReport(hello, 4); got != (domain.ProbeRunningVersion{AgentVersion: "0.6.10", StreamID: stream, Generation: 4}) {
		t.Fatalf("verified hello evidence = %+v", got)
	}

	missing := map[string]domain.ProbeRunningVersion{
		"missing stream":      runningVersionReport(Hello{AgentVersion: "0.6.10"}, 4),
		"missing version":     runningVersionReport(Hello{SessionIdentity: SessionIdentity{StreamID: stream}}, 4),
		"unexpected stream":   runningVersionReport(Hello{SessionIdentity: SessionIdentity{StreamID: "not-a-stream"}, AgentVersion: "0.6.10"}, 4),
		"no generation":       runningVersionReport(hello, 0),
		"negative generation": runningVersionReport(hello, -1),
	}
	for name, got := range missing {
		if got != (domain.ProbeRunningVersion{}) {
			t.Fatalf("%s reported evidence %+v", name, got)
		}
	}

	// The hello bound (128 bytes) is wider than the durable build text. An
	// over-long or non-printable version is reported as absent, never truncated:
	// a truncated version would be a different build string.
	long := hello
	long.AgentVersion = strings.Repeat("a", MaxAgentVersionBytes)
	if got := runningVersionReport(long, 1); got != (domain.ProbeRunningVersion{}) {
		t.Fatalf("over-long hello version reported evidence %+v", got)
	}
	unprintable := hello
	unprintable.AgentVersion = "0.6.10 beta!"
	if got := runningVersionReport(unprintable, 1); got != (domain.ProbeRunningVersion{}) {
		t.Fatalf("non-printable hello version reported evidence %+v", got)
	}
}
