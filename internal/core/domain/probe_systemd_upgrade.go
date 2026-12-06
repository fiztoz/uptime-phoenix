package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// ProbeUpgradeIntent binds one manual replacement to the original systemd layout,
// exact older and target bytes, deployment identity and authenticated source.
// Stage is the ORIGINAL install receipt even after subsequent upgrades.
type ProbeUpgradeIntent struct {
	Stage                                 ProbeBinaryStageIntent
	Previous, Target                      ProbeBinaryPin
	UpgradeID, OwnerID, ProbeID, StreamID string
	RequestedBy, BaselineGeneration       int64
}

// Valid excludes same-version repacks, architecture changes and unrelated hosts.
func (i ProbeUpgradeIntent) Valid() bool {
	return i.Stage.Valid() && i.Stage.Identity.Host.User == "root" && i.Previous.Valid() && i.Target.Valid() && i.Previous.Architecture == i.Stage.Identity.Binary.Architecture && i.Target.Architecture == i.Previous.Architecture && i.Previous.SHA256 != i.Target.SHA256 && newerProbeRelease(i.Target.Version, i.Previous.Version) && ValidProbeOperationID(i.UpgradeID) && ValidProbeOperationID(i.OwnerID) && ValidHubID(i.ProbeID) && ValidHubID(i.StreamID) && i.ProbeID != LocalProbeID && i.StreamID != LocalStreamID && i.RequestedBy > 0 && i.BaselineGeneration > 0
}

// Only monotonically increasing, canonical stable X.Y.Z releases are eligible.
func newerProbeRelease(target, previous string) bool {
	parse := func(v string) ([3]uint64, bool) {
		var n [3]uint64
		fields := strings.Split(v, ".")
		if len(fields) != 3 {
			return n, false
		}
		for j, s := range fields {
			x, e := strconv.ParseUint(s, 10, 32)
			if e != nil || strconv.FormatUint(x, 10) != s {
				return n, false
			}
			n[j] = x
		}
		return n, true
	}
	a, ok := parse(target)
	b, valid := parse(previous)
	if !ok || !valid {
		return false
	}
	for j := range a {
		if a[j] != b[j] {
			return a[j] > b[j]
		}
	}
	return false
}

// SigningMessage is distinct from stage/action grants. It binds the helper's
// one-use random challenge, complete original marker and both pinned releases.
func (i ProbeUpgradeIntent) SigningMessage(nonce [32]byte) []byte {
	if !i.Valid() || nonce == ([32]byte{}) {
		return nil
	}
	pin := func(p ProbeBinaryPin) string {
		return strings.Join([]string{p.Version, p.Architecture, p.SHA256, strconv.FormatInt(p.Size, 10)}, "\n")
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{"phoenix-systemd-upgrade-v1", i.Stage.MarkerSHA256(), pin(i.Previous), pin(i.Target), i.UpgradeID, i.OwnerID, i.ProbeID, i.StreamID, strconv.FormatInt(i.RequestedBy, 10), strconv.FormatInt(i.BaselineGeneration, 10), hex.EncodeToString(nonce[:])}, "\n")))
	return append([]byte("phoenix-systemd-upgrade-grant-v1\x00"), sum[:]...)
}

// ProbeUpgradeOperation is a durable non-secret receipt. Unknown is terminal for
// redispatch but remains exclusive: another operation cannot overwrite uncertainty.
type ProbeUpgradeOperation struct {
	Intent   ProbeUpgradeIntent
	State    string
	Deadline time.Time
}

// ProbeUpgradeStart names the admin-confirmed target and deployment public identity.
type ProbeUpgradeStart struct {
	UpgradeID, OwnerID, ProbeID, ClientFingerprint string
	RequestedBy                                    int64
	Target                                         ProbeBinaryPin
}
