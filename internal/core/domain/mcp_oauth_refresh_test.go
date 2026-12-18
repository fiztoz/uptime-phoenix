package domain

import (
	"errors"
	"testing"
)

func TestMCPRefreshSchedule(t *testing.T) {
	const now int64 = 10000
	scheduled := int64(0)
	for _, tc := range []struct{ at, want, wait int64 }{
		{now, 10300, 0},
		{now, 10600, 0},
		{now, 10900, 0},
		{now, 10900, 300},
		{now - 30, 10900, 330}, // clock rollback must not mint another slot
		{now + 299, 10900, 1},
		{now + 300, 11200, 0},
		{now + 300, 11200, 300},
		{now + 9000, 19300, 0}, // no unbounded credit after idle
	} {
		next, err := NextMCPRefreshSchedule(tc.at, scheduled)
		var limited *MCPOAuthRefreshLimit
		if next != tc.want || (tc.wait == 0 && err != nil) ||
			(tc.wait > 0 && (!errors.As(err, &limited) || limited.RetryAfterSeconds != tc.wait)) {
			t.Fatalf("at %d, scheduled %d: next=%d, err=%v", tc.at, scheduled, next, err)
		}
		scheduled = next
	}
}
