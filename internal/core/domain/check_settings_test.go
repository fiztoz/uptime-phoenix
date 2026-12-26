package domain

import (
	"crypto/sha256"
	"reflect"
	"slices"
	"testing"
	"time"
)

// Every setting of a monitor or its proxy either changes what a check result means, or it
// is listed here.
func TestCheckDigestCoversWhatAResultDependsOn(t *testing.T) {
	other := []string{"Name", "Description", "Owner", "CertExpiryNotify", "Interval", "RetryInterval", "MaxRetries", "ResendInterval"}
	digest := func(m *Monitor, p *Proxy) [sha256.Size]byte {
		t.Helper()
		sum, err := CheckDigest(m, p)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	// change alters one field of a struct.
	change := func(field reflect.Value) {
		switch value := field.Addr().Interface().(type) {
		case *string:
			*value += "x"
		case *bool:
			*value = !*value
		case *int:
			*value++
		case *int64:
			*value++
		case *float64:
			*value++
		case **int64:
			*value = new(int64)
		case *[]string:
			*value = append(slices.Clone(*value), "x")
		case *map[string]any:
			*value = map[string]any{"url": "https://other.example"}
		case *time.Time:
			*value = value.Add(time.Second)
		default:
			t.Fatalf("this test can't change a field of the type %s", field.Type())
		}
	}
	proxy := Proxy{ID: 4, Protocol: "http", Host: "proxy.example", Port: 3128, Active: true}
	for _, kind := range []string{"http", "push"} {
		monitor := Monitor{ID: 1, Name: "site", Type: kind, Active: true, Interval: 60, Timeout: 10, Config: map[string]any{"url": "https://site.example"}, AcceptedStatusCodes: []string{"200-299"}}
		before := digest(&monitor, &proxy)
		for i := range reflect.TypeFor[Monitor]().NumField() {
			name, changed := reflect.TypeFor[Monitor]().Field(i).Name, monitor
			change(reflect.ValueOf(&changed).Elem().Field(i))
			want := slices.Contains(other, name) && (name != "Interval" || kind != "push")
			if same := digest(&changed, &proxy) == before; same != want {
				t.Errorf("%s monitor, %s changed: result stays valid = %t, want %t", kind, name, same, want)
			}
		}
		for i := range reflect.TypeFor[Proxy]().NumField() {
			changed := proxy
			change(reflect.ValueOf(&changed).Elem().Field(i))
			if digest(&monitor, &changed) == before {
				t.Errorf("%s monitor, proxy %s changed: result stays valid", kind, reflect.TypeFor[Proxy]().Field(i).Name)
			}
		}
		if digest(&monitor, nil) == before {
			t.Errorf("%s monitor, proxy removed: result stays valid", kind)
		}
		if monitor.Name != "site" || monitor.Interval != 60 {
			t.Fatalf("the monitor was changed: %+v", monitor)
		}
	}
	if _, err := CheckDigest(nil, nil); err == nil {
		t.Fatal("digest without a monitor")
	}
}
