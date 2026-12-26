package repository

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

// The hub may run for months and see many saves, so what it remembers about the applied
// revisions must not grow without end. The newest revision always stays known.
func TestLocalChannelVersionsStayBounded(t *testing.T) {
	for _, active := range []int{0, 1, 999} {
		t.Run(fmt.Sprint(active, " channels"), func(t *testing.T) {
			channels := make(map[int64][sha256.Size]byte, active)
			for id := range active {
				channels[int64(id)] = sha256.Sum256(fmt.Append(nil, id))
			}
			var versions localChannelVersions
			most := 0
			for revision := range 3 * maxLocalChannelDigests / (active + 1) {
				version := localConfigVersion{revision: int64(revision)}
				versions.remember(version, channels)
				if known, ok := versions.opened[version]; !ok || len(known) != active {
					t.Fatalf("revision %d is not remembered", revision)
				}
				most = max(most, len(versions.opened)*(active+1))
			}
			if most > maxLocalChannelDigests || most < maxLocalChannelDigests/2 {
				t.Fatalf("at most %d digests were remembered at once; want nearly %d", most, maxLocalChannelDigests)
			}
		})
	}
}
