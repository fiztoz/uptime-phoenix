package scheduler

import (
	"testing"
	"time"
)

func TestCronNextStart(t *testing.T) {
	bangkok, err := time.LoadLocation("Asia/Bangkok")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 12, 18, 0, 0, 0, time.UTC) // 01:00 on the 13th in Bangkok
	next, ok := NewCronEvaluator().NextStart("0 2 * * *", now, bangkok)
	if want := time.Date(2027, 1, 13, 2, 0, 0, 0, bangkok); !ok || !next.Equal(want) {
		t.Fatalf("next start = %v, %t; want %v", next, ok, want)
	}
	for _, expr := range []string{"every night", "0 0 31 2 *"} {
		if next, ok := NewCronEvaluator().NextStart(expr, now, nil); ok {
			t.Errorf("%q starts at %v", expr, next)
		}
	}
}
