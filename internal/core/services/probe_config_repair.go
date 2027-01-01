package services

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// A region's settings are applied as one document, so a single stored value the
// document cannot carry would stop every check in that region. The functions
// below replace such values with the closest usable ones while the document is
// resolved. They change copies, never the source or the database, and always
// give the same result for the same source, because the document is rebuilt and
// compared with the applied one.

const (
	maxConfigTags           = 256
	maxConfigTagValueBytes  = 4096
	maxRemoteNameBytes      = 255
	maxConfigStatusCodeSize = 64
	// unusableProxyHost never resolves (RFC 6761), so only the monitors behind a
	// proxy whose address is not usable fail.
	unusableProxyHost = "unusable-proxy-host.invalid"
)

// usableConfigName returns a non-blank name within the limit. Probes released
// before names were counted in characters accept 255 bytes.
func usableConfigName(name, kind string, id int64, remote bool) string {
	name = strings.ToValidUTF8(name, "\uFFFD")
	if strings.TrimSpace(name) == "" {
		return kind + " " + strconv.FormatInt(id, 10)
	}
	if utf8.RuneCountInString(name) > domain.MaxConfigNameLength {
		name = string([]rune(name)[:domain.MaxConfigNameLength])
	}
	if remote {
		name = cutConfigText(name, maxRemoteNameBytes)
	}
	if strings.TrimSpace(name) == "" {
		return kind + " " + strconv.FormatInt(id, 10)
	}
	return name
}

// cutConfigText shortens text to at most limit bytes without splitting a
// character.
func cutConfigText(text string, limit int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func usableConfigCount(value, maximum int) int {
	return max(0, min(value, maximum))
}

func usableConfigMonitor(source *domain.Monitor, remote bool) *domain.Monitor {
	m := *source
	m.Name = usableConfigName(m.Name, "Monitor", m.ID, remote)
	m.Description = cutConfigText(m.Description, domain.MaxConfigTextBytes)
	m.Owner = cutConfigText(m.Owner, domain.MaxConfigTextBytes)
	if m.Interval <= 0 {
		m.Interval = 60
	}
	m.Interval = min(m.Interval, domain.MaxConfigCount)
	if m.Timeout <= 0 || math.IsNaN(m.Timeout) {
		m.Timeout = min(30, float64(m.Interval)*0.8)
	}
	m.Timeout = min(m.Timeout, domain.MaxConfigCount)
	m.RetryInterval = usableConfigCount(m.RetryInterval, domain.MaxConfigCount)
	m.MaxRetries = usableConfigCount(m.MaxRetries, domain.MaxConfigCount)
	m.ResendInterval = usableConfigCount(m.ResendInterval, domain.MaxConfigMinutes)
	codes := make([]string, 0, len(source.AcceptedStatusCodes))
	for _, code := range source.AcceptedStatusCodes {
		if code != "" && len(code) <= maxConfigStatusCodeSize && len(codes) < domain.MaxAcceptedStatusCodes && !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	m.AcceptedStatusCodes = codes
	return &m
}

// usableConfigTags keeps one value for each tag name.
func usableConfigTags(source []domain.ProbeConfigTag, remote bool) []domain.ProbeConfigTag {
	tags := make([]domain.ProbeConfigTag, 0, len(source))
	for _, tag := range source {
		if strings.TrimSpace(tag.Name) == "" {
			continue
		}
		tags = append(tags, domain.ProbeConfigTag{Name: usableConfigName(tag.Name, "Tag", 0, remote), Value: cutConfigText(tag.Value, maxConfigTagValueBytes)})
	}
	slices.SortFunc(tags, func(a, b domain.ProbeConfigTag) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
	})
	tags = slices.CompactFunc(tags, func(a, b domain.ProbeConfigTag) bool { return a.Name == b.Name })
	return tags[:min(len(tags), maxConfigTags)]
}

// usableConfigPolicy handles steps left without a channel, which happens when
// their only channel is deleted. The hub keeps them: escalations under way name
// their next step by number, and a step without channels sends nothing. Probes
// released before this refuse such a step, so there it is left out and its wait
// goes to the step after it, which keeps the timing of the ladder.
func usableConfigPolicy(source *domain.EscalationPolicy, remote bool) *domain.EscalationPolicy {
	if !remote || !slices.ContainsFunc(source.Steps, func(step domain.EscalationStep) bool { return len(step.NotificationIDs) == 0 }) {
		return source
	}
	policy := *source
	steps := slices.Clone(source.Steps)
	slices.SortStableFunc(steps, func(a, b domain.EscalationStep) int { return cmp.Compare(a.StepOrder, b.StepOrder) })
	policy.Steps = make([]domain.EscalationStep, 0, len(steps))
	wait := 0
	for _, step := range steps {
		wait = min(wait+step.WaitMinutes, maxEscalationWaitMinutes)
		if len(step.NotificationIDs) == 0 {
			continue
		}
		step.StepOrder, step.WaitMinutes = len(policy.Steps)+1, wait
		policy.Steps = append(policy.Steps, step)
		wait = 0
	}
	return &policy
}

// usableConfigChannel also drops a layout that was changed to another provider
// after the channel selected it; the channel then uses its built-in layout.
func usableConfigChannel(source *domain.Notification, templates map[int64]*domain.NotificationTemplate, remote bool) *domain.Notification {
	n := *source
	n.Name = usableConfigName(n.Name, "Channel", n.ID, remote)
	if n.TemplateID != nil {
		if template := templates[*n.TemplateID]; template != nil && template.Provider != n.Type {
			n.TemplateID = nil
		}
	}
	return &n
}

func usableConfigProxy(source *domain.Proxy) *domain.Proxy {
	if domain.ValidProxyHost(source.Host) {
		return source
	}
	proxy := *source
	proxy.Host = unusableProxyHost
	return &proxy
}
