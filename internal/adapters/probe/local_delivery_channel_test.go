package probe

import (
	"crypto/sha256"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestLocalDeliveryChannelComparison(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*domain.LocalProbeConfigDefinition)
		match  bool
	}{
		{"unrelated monitor", func(d *domain.LocalProbeConfigDefinition) { d.Assignments[1].Monitor.Description = "changed" }, true},
		{"other channel", func(d *domain.LocalProbeConfigDefinition) { d.Notifications[0].Name = "changed" }, true},
		{"provider settings", func(d *domain.LocalProbeConfigDefinition) {
			d.Notifications[1].Config["url"] = "https://changed.example.test"
		}, false},
		{"channel disabled", func(d *domain.LocalProbeConfigDefinition) { d.Notifications[1].Active = false }, false},
		{"channel removed", func(d *domain.LocalProbeConfigDefinition) {
			d.Assignments[1].NotificationLinks = nil
			d.Notifications = d.Notifications[:1]
			d.Templates = nil
		}, false},
		{"template body", func(d *domain.LocalProbeConfigDefinition) { d.Templates[0].BodyTemplate = "changed {{monitor.name}}" }, false},
		{"template settings", func(d *domain.LocalProbeConfigDefinition) { d.Templates[0].Config = map[string]any{"custom": true} }, false},
		{"ack URL", func(d *domain.LocalProbeConfigDefinition) { d.Notifications[1].IncludeAckURL = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			digest := func(d domain.LocalProbeConfigDefinition) ([sha256.Size]byte, bool) {
				document, err := LocalConfigEncoder{}.EncodeLocal(d)
				if err != nil {
					t.Fatal(err)
				}
				channels, err := LocalConfigEncoder{}.LocalDeliveryChannels(document, d.Target)
				if err != nil {
					t.Fatal(err)
				}
				channel, active := channels[101]
				return channel, active
			}
			before, active := digest(localDefinitionFixture())
			if !active {
				t.Fatal("the channel has no digest")
			}
			next := localDefinitionFixture()
			next.Revision++
			tc.change(&next)
			if after, active := digest(next); (active && after == before) != tc.match {
				t.Fatalf("same digest: %v, active: %v; want a match: %v", after == before, active, tc.match)
			}
		})
	}
}
