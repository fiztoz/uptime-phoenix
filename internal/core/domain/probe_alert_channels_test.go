package domain

import (
	"errors"
	"reflect"
	"testing"
)

func TestProbeAlertChannelsLinksFor(t *testing.T) {
	own := []MonitorNotification{{ID: 5, MonitorID: 42, NotificationID: 7, IncludeTarget: true}}
	list := ProbeAlertChannels{Revision: 1, Channels: []ProbeAlertChannel{{NotificationID: 8}, {NotificationID: 9, IncludeTarget: true}}}
	for _, tc := range []struct {
		name string
		set  ProbeAlertChannels
		own  []MonitorNotification
		want []MonitorNotification
	}{
		{"no list keeps the monitor's links", ProbeAlertChannels{}, own, own},
		{"emptied list keeps the monitor's links", ProbeAlertChannels{Revision: 4, Channels: []ProbeAlertChannel{}}, own, own},
		{"list replaces the monitor's links", list, own, []MonitorNotification{{MonitorID: 42, NotificationID: 8}, {MonitorID: 42, NotificationID: 9, IncludeTarget: true}}},
		{"quiet monitor stays quiet", list, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.set.LinksFor(42, tc.own); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("links = %+v; want %+v", got, tc.want)
			}
		})
	}
}

func TestValidateProbeAlertChannels(t *testing.T) {
	many := make([]ProbeAlertChannel, MaxProbeAlertChannels+1)
	for i := range many {
		many[i].NotificationID = int64(i + 1)
	}
	for name, bad := range map[string]ProbeAlertChannels{
		"negative revision": {Revision: -1},
		"zero channel":      {Channels: []ProbeAlertChannel{{}}},
		"duplicate channel": {Channels: []ProbeAlertChannel{{NotificationID: 3}, {NotificationID: 3, IncludeTarget: true}}},
		"too many channels": {Channels: many},
	} {
		if err := ValidateProbeAlertChannels(bad); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	for _, good := range []ProbeAlertChannels{{}, {Revision: 2, Channels: many[:MaxProbeAlertChannels]}} {
		if err := ValidateProbeAlertChannels(good); err != nil {
			t.Errorf("valid list refused: %v", err)
		}
	}
}
