package repository_test

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"gopkg.in/yaml.v3"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestConfigProbeAlertChannelsContract takes YAML documents through the config
// handlers, the production service and the stores of both engines, and reads
// each probe's list back from the store that builds its configuration.
func TestConfigProbeAlertChannelsContract(t *testing.T) {
	const head = `apiVersion: phoenix.dev/v1
kind: Config
spec:
  notifications:
    - {key: team-us, name: team-us, type: webhook, config: {url: "https://example.test/us"}}
`
	const pager = `    - {key: pager, name: pager, type: webhook, config: {url: "https://example.test/pager"}}
`
	const monitors = `  monitors:
    - key: api
      name: API
      type: http
      interval: 60
      config: {url: "https://example.test"}
      probe_assignments: [{probe: local}, {probe: us-east}]
`
	probe := func(extra string) string {
		return "  probes:\n    - key: us-east\n      name: US East\n" + extra
	}
	const both = "      alert_channels:\n        - {notification: team-us}\n        - {notification: pager, include_target: false}\n"

	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newRestoreFixture(t, engine)
			store := repository.NewProbeAlertChannelStore(f.probes.db)
			f.config.SetProbeRegistry(f.probes.registry)
			f.config.SetProbeAssignments(f.probes.assignments)
			f.config.SetProbeAlertChannels(store)
			f.config.SetFleetActivationGate(m5AwareFleetGate())
			h := handlers.NewConfigHandlers(f.config)

			call := func(handler echo.HandlerFunc, body string) *httptest.ResponseRecorder {
				t.Helper()
				rec := httptest.NewRecorder()
				c := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), rec)
				c.Set(handlers.ContextUserIDKey, f.userID)
				if err := handler(c); err != nil {
					t.Fatal(err)
				}
				return rec
			}
			// apply returns the written changes of the list by probe key.
			apply := func(body string) (int, map[string]services.ConfigChangeAction) {
				t.Helper()
				rec := call(h.Apply, body)
				if rec.Code != http.StatusOK {
					t.Fatalf("apply: %d %s", rec.Code, rec.Body)
				}
				var res services.ConfigApplyResult
				if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
					t.Fatal(err)
				}
				if res.Plan.Creates+res.Plan.Updates+res.Plan.Deletes != 0 {
					t.Fatalf("the document still differs after its apply: %+v", res.Plan.Changes)
				}
				lists := map[string]services.ConfigChangeAction{}
				for _, change := range res.Applied {
					if change.Kind == "probe_alert_channels" {
						lists[change.Key] = change.Action
					}
				}
				return len(res.Applied), lists
			}
			saved := func(probeKey string) domain.ProbeAlertChannels {
				t.Helper()
				p, err := f.probes.registry.GetByKey(t.Context(), probeKey)
				if err != nil {
					t.Fatal(err)
				}
				list, err := store.Get(t.Context(), p.ID)
				if err != nil {
					t.Fatal(err)
				}
				return list
			}
			channel := func(key string, include bool) domain.ProbeAlertChannel {
				t.Helper()
				k, err := f.keys.GetByKey(t.Context(), domain.ConfigResourceNotification, key)
				if err != nil {
					t.Fatal(err)
				}
				return domain.ProbeAlertChannel{NotificationID: k.ResourceID, IncludeTarget: include}
			}
			expect := func(probeKey string, revision int64, channels ...domain.ProbeAlertChannel) {
				t.Helper()
				want := domain.ProbeAlertChannels{Revision: revision, Channels: append([]domain.ProbeAlertChannel{}, channels...)}
				slices.SortFunc(want.Channels, func(a, b domain.ProbeAlertChannel) int { return cmp.Compare(a.NotificationID, b.NotificationID) })
				if got := saved(probeKey); !reflect.DeepEqual(got, want) {
					t.Fatalf("saved list = %+v, want %+v", got, want)
				}
			}

			full := head + pager + probe(both) + monitors
			if _, lists := apply(full); lists["us-east"] != services.ConfigActionCreate {
				t.Fatalf("first apply changed %v", lists)
			}
			team, page := channel("team-us", true), channel("pager", false)
			expect("us-east", 1, team, page)
			if n, _ := apply(full); n != 0 {
				t.Fatalf("second apply wrote %d changes", n)
			}

			export := call(h.Export, "")
			if export.Code != http.StatusOK || !strings.Contains(export.Body.String(), "alert_channels:") {
				t.Fatalf("export: %d %s", export.Code, export.Body)
			}
			if n, _ := apply(export.Body.String()); n != 0 {
				t.Fatalf("applying the export wrote %d changes", n)
			}

			// Left out, or without a value, the list is not managed.
			for _, unmanaged := range []string{"", "      alert_channels:\n"} {
				if n, _ := apply(head + pager + probe(unmanaged) + monitors); n != 0 {
					t.Fatalf("a document without a list wrote %d changes", n)
				}
			}
			expect("us-east", 1, team, page)

			// Pruning a channel takes it off the list, as deleting it does.
			pruned := `{"prune": true, "document": ` + asJSON(t, head+probe("")+monitors) + `}`
			if rec := call(h.Apply, pruned); rec.Code != http.StatusOK {
				t.Fatalf("prune: %d %s", rec.Code, rec.Body)
			}
			expect("us-east", 1, team)

			if _, lists := apply(head + probe("      alert_channels: []\n") + monitors); lists["us-east"] != services.ConfigActionUpdate {
				t.Fatalf("clearing changed %v", lists)
			}
			expect("us-east", 2)

			// A disabled probe gets its first list, and keeps it until it is enabled.
			disabled := func(list string) string {
				return head + "  probes:\n    - key: eu-west\n      name: EU West\n      enabled: false\n" + list
			}
			const one = "      alert_channels: [{notification: team-us}]\n"
			apply(disabled(one))
			expect("eu-west", 1, team)
			rec := call(h.Apply, disabled("      alert_channels: []\n"))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "probe eu-west is disabled") {
				t.Fatalf("change on a disabled probe: %d %s", rec.Code, rec.Body)
			}
			expect("eu-west", 1, team)

			rec = call(h.Validate, head+probe("      alert_channels: [{notification: nobody}]\n"))
			if !strings.Contains(rec.Body.String(), "probe us-east: unknown notification key nobody") {
				t.Fatalf("validate: %s", rec.Body)
			}
		})
	}
}

// asJSON turns a YAML document into the JSON of a request with options.
func asJSON(t *testing.T, document string) string {
	t.Helper()
	doc := &services.ConfigDocument{}
	if err := yaml.Unmarshal([]byte(document), doc); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
