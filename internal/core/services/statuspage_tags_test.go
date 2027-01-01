package services

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type publicTagReader struct {
	tags  map[int64][]MonitorTagDetail
	err   error
	asked []int64
}

func (r *publicTagReader) TagsForMonitors(_ context.Context, ids []int64) (map[int64][]MonitorTagDetail, error) {
	r.asked = append(r.asked, ids...)
	return r.tags, r.err
}

// publicTagsOnPage serves a page with monitor 7 and returns that monitor as a
// visitor receives it.
func publicTagsOnPage(t *testing.T, showTags bool, tags *publicTagReader) map[string]any {
	t.Helper()
	page := &domain.StatusPage{ID: 1, Slug: "main", Title: "Main", Published: true, ShowTags: showTags}
	svc := certSPService(page, &domain.Monitor{ID: 7, Name: "API", Type: "http"}, nil)
	// By name, so that this file also compiles where pages have no tags yet.
	if set := reflect.ValueOf(svc).MethodByName("SetTagReader"); set.IsValid() {
		set.Call([]reflect.Value{reflect.ValueOf(tags)})
	}
	resp, err := svc.GetPublicStatus(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(resp.Monitors)
	if err != nil {
		t.Fatal(err)
	}
	var monitors []map[string]any
	if err := json.Unmarshal(raw, &monitors); err != nil {
		t.Fatal(err)
	}
	if len(monitors) != 1 {
		t.Fatalf("monitors on the page = %d; want 1", len(monitors))
	}
	return monitors[0]
}

func TestPublicStatusShowsTagsOnlyWhenThePageAsks(t *testing.T) {
	tags := map[int64][]MonitorTagDetail{
		7: {{TagID: 3, Name: "region", Value: "sg", Color: "#3366ff"}},
		8: {{TagID: 4, Name: "internal", Value: "billing", Color: "#ff0000"}},
	}

	reader := &publicTagReader{tags: tags}
	got := publicTagsOnPage(t, true, reader)["tags"]
	want := []any{map[string]any{"name": "region", "value": "sg", "color": "#3366ff"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tags on a page that shows them = %v; want %v", got, want)
	}
	if !reflect.DeepEqual(reader.asked, []int64{7}) {
		t.Fatalf("tags were read for monitors %v; want only the one on the page", reader.asked)
	}

	reader = &publicTagReader{tags: tags}
	if got, ok := publicTagsOnPage(t, false, reader)["tags"]; ok || len(reader.asked) != 0 {
		t.Fatalf("a page that does not show tags carries %v (read for %v)", got, reader.asked)
	}
}

func TestPublicStatusSurvivesAFailedTagLookup(t *testing.T) {
	monitor := publicTagsOnPage(t, true, &publicTagReader{err: errors.New("database is gone")})
	if monitor["name"] != "API" {
		t.Fatalf("monitor = %v; want it on the page without tags", monitor)
	}
}
