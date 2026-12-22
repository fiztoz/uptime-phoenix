package domain

import "reflect"

// SameEdgeDeliveryChannel reports whether two accepted graphs of one probe send
// through the same active provider settings and referenced template. It ignores
// document revisions and display names, neither of which changes where or how an
// alert is sent. Neither graph supplies current send authority: callers must
// still check the monitor, link and incident against the current graph.
func SameEdgeDeliveryChannel(previous, current *EdgeResolvedConfig, notificationID int64) bool {
	if previous == nil || current == nil || previous.Metadata.ProbeConfigTarget != current.Metadata.ProbeConfigTarget {
		return false
	}
	before, beforeTemplate, ok := edgeDeliveryChannel(previous, notificationID)
	if !ok {
		return false
	}
	after, afterTemplate, ok := edgeDeliveryChannel(current, notificationID)
	return ok && reflect.DeepEqual(before, after) && reflect.DeepEqual(beforeTemplate, afterTemplate)
}

func edgeDeliveryChannel(config *EdgeResolvedConfig, notificationID int64) (Notification, NotificationTemplate, bool) {
	resolved, ok := config.Channels[notificationID]
	if !ok || resolved.Notification == nil || resolved.Notification.ID != notificationID || !resolved.Notification.Active {
		return Notification{}, NotificationTemplate{}, false
	}
	channel := *resolved.Notification
	channel.Name = ""
	if channel.TemplateID == nil {
		return channel, NotificationTemplate{}, true
	}
	stored := config.Templates[*channel.TemplateID]
	if stored == nil {
		return Notification{}, NotificationTemplate{}, false
	}
	template := *stored
	template.Name = ""
	return channel, template, true
}
