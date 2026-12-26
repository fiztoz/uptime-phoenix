package probe

import (
	"crypto/sha256"
	"encoding/json"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.LocalProbeConfigChannelReader = LocalConfigEncoder{}

// LocalDeliveryChannels digests provider settings and the referenced template, not the
// probe-wide document revision or unrelated monitor/dependency settings. The document
// supplies no current send authority.
func (LocalConfigEncoder) LocalDeliveryChannels(document []byte, target domain.ProbeConfigTarget) (map[int64][sha256.Size]byte, error) {
	snapshot, err := DecodeLocalConfigSnapshot(document)
	if err != nil || snapshot.HubID != target.HubID || snapshot.ProbeID != target.ProbeID {
		return nil, domain.ErrValidation
	}
	templates := make(map[int64]*ConfigTemplate, len(snapshot.NotificationTemplates))
	for _, template := range snapshot.NotificationTemplates {
		template.Version = 0
		templates[template.ID] = &template
	}
	digests := make(map[int64][sha256.Size]byte, len(snapshot.NotificationChannels))
	for _, channel := range snapshot.NotificationChannels {
		if !channel.Active {
			continue
		}
		var template *ConfigTemplate
		if channel.TemplateID != nil {
			if template = templates[*channel.TemplateID]; template == nil {
				continue
			}
		}
		channel.Version = 0
		settings, err := json.Marshal(struct {
			Channel  ConfigChannel
			Template *ConfigTemplate
		}{channel, template})
		if err != nil {
			return nil, domain.ErrValidation
		}
		digests[channel.ID] = sha256.Sum256(settings)
		clear(settings)
	}
	return digests, nil
}
