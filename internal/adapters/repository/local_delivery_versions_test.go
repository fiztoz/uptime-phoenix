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
				versions.remember(version, channels, maxLocalChannelDigests)
				if known, ok := versions.recall(version, maxLocalChannelDigests); !ok || len(known) != active {
					t.Fatalf("revision %d is not remembered", revision)
				}
				most = max(most, (len(versions.recent)+len(versions.older))*(active+1))
			}
			if most > maxLocalChannelDigests || most < maxLocalChannelDigests/2 {
				t.Fatalf("at most %d digests were remembered at once; want nearly %d", most, maxLocalChannelDigests)
			}
		})
	}
}

// A slow check compares the revision it started with, while others are saved and opened.
func TestLocalRevisionsKeepWhatIsUsed(t *testing.T) {
	const limit, monitors = 100, 9
	var revisions localRevisions[int]
	values := make(map[int64]int, monitors)
	for id := range monitors {
		values[int64(id)] = id
	}
	used := localConfigVersion{revision: 1}
	revisions.remember(used, values, limit)
	for revision := range 1000 {
		revisions.remember(localConfigVersion{revision: int64(revision + 2)}, values, limit)
		if known, ok := revisions.recall(used, limit); !ok || len(known) != monitors {
			t.Fatalf("the used revision was dropped after %d others", revision+1)
		}
		if kept := (len(revisions.recent) + len(revisions.older)) * (monitors + 1); kept > limit {
			t.Fatalf("%d values are kept; the limit is %d", kept, limit)
		}
	}
	if _, ok := revisions.recall(localConfigVersion{revision: 2}, limit); ok {
		t.Fatal("an unused revision was kept")
	}
}
