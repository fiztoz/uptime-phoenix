package repository

import (
	"context"
	"encoding/json"

	"github.com/uptrace/bun"
)

// The input IDs are sorted and unique. Drive both locking reads from these IDs:
// MariaDB can implement a large IN list by scanning and locking unrelated
// monitors, including a local monitor whose lease a worker needs to commit.
func lockMariaDBObservationMonitors(ctx context.Context, tx bun.Tx, ids []int64) ([]int64, error) {
	const requested = " FROM JSON_TABLE(?, '$[*]' COLUMNS (id BIGINT PATH '$')) AS ids "
	keys, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	var found []int64
	err = tx.NewRaw("SELECT m.id"+requested+
		"STRAIGHT_JOIN monitors AS m ON m.id = ids.id ORDER BY ids.id LOCK IN SHARE MODE",
		string(keys)).Scan(ctx, &found)
	if err != nil || len(found) == 0 {
		return found, err
	}

	// Only existing monitors have assignment authority. Probe each set key,
	// including absent legacy sets, after acquiring the monitor locks.
	keys, err = json.Marshal(found)
	if err != nil {
		return nil, err
	}
	var sets []int64
	err = tx.NewRaw("SELECT s.monitor_id"+requested+
		"STRAIGHT_JOIN monitor_probe_assignment_sets AS s ON s.monitor_id = ids.id ORDER BY ids.id LOCK IN SHARE MODE",
		string(keys)).Scan(ctx, &sets)
	return found, err
}
