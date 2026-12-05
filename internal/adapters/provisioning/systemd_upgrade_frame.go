package provisioning

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"unicode/utf8"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// SSHProbeSystemdUpgradeCommand is the single fixed remote upgrade helper
// invocation. There is no caller command, argument, path, shell fragment,
// environment request, PTY, subsystem, forwarding or sudo, and the helper
// installs nothing by itself: it verifies one signed one-shot intent, then
// hands the fixed descriptors and the signed payload to the host-side apply
// implementation.
const SSHProbeSystemdUpgradeCommand = "/usr/local/bin/phoenix-probe-admin systemd-upgrade-authorized"

// Fixed outcome strings. They are the only values a caller may persist for one
// upgrade attempt, and the only values the helper may return on the wire.
const (
	// ProbeSystemdUpgradeVerified means the helper reported that the new
	// release is installed, restarted and kept.
	ProbeSystemdUpgradeVerified = "verified"
	// ProbeSystemdUpgradeRolledBack means the helper reported that it restored
	// the previous release inside the fixed protocol.
	ProbeSystemdUpgradeRolledBack = "rolled_back"
	// ProbeSystemdUpgradeNotStarted means the helper reported that it applied
	// nothing. The hub may only return it when the helper itself declared it or
	// no signed request ever reached the host.
	ProbeSystemdUpgradeNotStarted = "not_started"
	// ProbeSystemdUpgradeUnknown means an effect may have occurred and no
	// complete outcome was observed. It is never resolved locally.
	ProbeSystemdUpgradeUnknown = "unknown"
)

// ErrProbeSystemdUpgradeProtocol is an internal framing failure kept private:
// every helper-visible failure collapses to a fixed state line or sentinel.
var errProbeSystemdUpgradeProtocol = errors.New("systemd upgrade protocol")

const (
	// ProbeSystemdUpgradePrefixSize is the fixed PHXUPG1 newline magic.
	ProbeSystemdUpgradePrefixSize = 8
	// MaxProbeSystemdUpgradeJSONSize bounds the upgrade JSON object. The stage
	// header keeps its own existing bound and is not repeated here.
	MaxProbeSystemdUpgradeJSONSize = 2048
	// ProbeSystemdUpgradeGrantFrameSize is the fixed PHXGRT2 newline magic plus
	// one raw 64-byte Ed25519 signature over the helper-bound message.
	ProbeSystemdUpgradeGrantFrameSize = 8 + 64
	// MaxProbeSystemdUpgradeLineSize bounds one helper protocol line. The
	// largest fixed line is well under it.
	MaxProbeSystemdUpgradeLineSize = 128
)

const (
	systemdUpgradeMagic      = "PHXUPG1\n"
	systemdUpgradeGrantMagic = "PHXGRT2\n"

	systemdUpgradeSwitchedLine   = `{"state":"systemd_upgrade_switched"}` + "\n"
	systemdUpgradeCommitLine     = `{"state":"systemd_upgrade_commit"}` + "\n"
	systemdUpgradeRollbackLine   = `{"state":"systemd_upgrade_rollback"}` + "\n"
	systemdUpgradeVerifiedLine   = `{"state":"systemd_upgrade_verified"}` + "\n"
	systemdUpgradeRolledBackLine = `{"state":"systemd_upgrade_rolled_back"}` + "\n"
	systemdUpgradeNotStartedLine = `{"state":"systemd_upgrade_not_started"}` + "\n"
	systemdUpgradeUnknownLine    = `{"state":"systemd_upgrade_unknown"}` + "\n"
)

// probeSystemdUpgradeDTO is the flat wire object. Domain structs stay untagged;
// callers assign validated fields after this decode.
type probeSystemdUpgradeDTO struct {
	UpgradeID          string `json:"upgrade_id"`
	OwnerID            string `json:"owner_id"`
	ProbeID            string `json:"probe_id"`
	StreamID           string `json:"stream_id"`
	RequestedBy        int64  `json:"requested_by"`
	BaselineGeneration int64  `json:"baseline_generation"`
	PreviousVersion    string `json:"previous_version"`
	PreviousArch       string `json:"previous_architecture"`
	PreviousSHA256     string `json:"previous_sha256"`
	PreviousSize       int64  `json:"previous_size"`
	TargetVersion      string `json:"target_version"`
	TargetArch         string `json:"target_architecture"`
	TargetSHA256       string `json:"target_sha256"`
	TargetSize         int64  `json:"target_size"`
	HelperVersion      string `json:"helper_version"`
	HelperArch         string `json:"helper_architecture"`
	HelperSHA256       string `json:"helper_sha256"`
	HelperSize         int64  `json:"helper_size"`
}

// EncodeProbeSystemdUpgradeFrame writes the fixed magic, the unchanged binary
// stage header of the original install receipt, and the bounded upgrade JSON
// binding both pins and the helper build. Invalid input returns nil; neither
// the grant signature nor any payload byte is part of this codec.
func EncodeProbeSystemdUpgradeFrame(intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin) ([]byte, error) {
	if !intent.Valid() || !helperBindable(intent, helper) {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	header, err := EncodeProbeBinaryStageHeader(intent.Stage)
	if err != nil || len(header) == 0 || len(header) > ProbeBinaryStagePrefixSize+MaxProbeBinaryStageHeaderSize {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	body, err := json.Marshal(probeSystemdUpgradeDTO{
		UpgradeID:          intent.UpgradeID,
		OwnerID:            intent.OwnerID,
		ProbeID:            intent.ProbeID,
		StreamID:           intent.StreamID,
		RequestedBy:        intent.RequestedBy,
		BaselineGeneration: intent.BaselineGeneration,
		PreviousVersion:    intent.Previous.Version,
		PreviousArch:       intent.Previous.Architecture,
		PreviousSHA256:     intent.Previous.SHA256,
		PreviousSize:       intent.Previous.Size,
		TargetVersion:      intent.Target.Version,
		TargetArch:         intent.Target.Architecture,
		TargetSHA256:       intent.Target.SHA256,
		TargetSize:         intent.Target.Size,
		HelperVersion:      helper.Version,
		HelperArch:         helper.Architecture,
		HelperSHA256:       helper.SHA256,
		HelperSize:         helper.Size,
	})
	if err != nil || len(body) == 0 || len(body) > MaxProbeSystemdUpgradeJSONSize {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	out := make([]byte, 0, ProbeSystemdUpgradePrefixSize+4+len(header)+4+len(body))
	out = append(out, systemdUpgradeMagic...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(header)))
	out = append(out, header...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(body)))
	return append(out, body...), nil
}

// DecodeProbeSystemdUpgradeFrame parses exactly one complete frame into a
// valid upgrade intent and the helper pin it was signed for. The slice must
// hold the magic, the stage header, the upgrade JSON and nothing else: no
// grant frame, payload, trailer or padding is accepted.
func DecodeProbeSystemdUpgradeFrame(frame []byte) (domain.ProbeUpgradeIntent, domain.ProbeBinaryPin, error) {
	var zeroIntent domain.ProbeUpgradeIntent
	var zeroPin domain.ProbeBinaryPin
	if len(frame) < ProbeSystemdUpgradePrefixSize+8 || string(frame[:ProbeSystemdUpgradePrefixSize]) != systemdUpgradeMagic {
		return zeroIntent, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	rest := frame[ProbeSystemdUpgradePrefixSize:]
	stageLen, ok := systemdUpgradeTakeUint32(&rest)
	if !ok || stageLen < ProbeBinaryStagePrefixSize || stageLen > ProbeBinaryStagePrefixSize+MaxProbeBinaryStageHeaderSize || len(rest) < int(stageLen)+4 {
		return zeroIntent, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	stage, err := DecodeProbeBinaryStageHeader(rest[:stageLen])
	if err != nil {
		return zeroIntent, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	rest = rest[stageLen:]
	jsonLen, ok := systemdUpgradeTakeUint32(&rest)
	if !ok || jsonLen == 0 || jsonLen > MaxProbeSystemdUpgradeJSONSize || len(rest) != int(jsonLen) {
		return zeroIntent, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	dto, ok := decodeProbeSystemdUpgradeJSON(rest)
	if !ok {
		return zeroIntent, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	intent := domain.ProbeUpgradeIntent{
		Stage:              stage,
		Previous:           domain.ProbeBinaryPin{Version: dto.PreviousVersion, Architecture: dto.PreviousArch, SHA256: dto.PreviousSHA256, Size: dto.PreviousSize},
		Target:             domain.ProbeBinaryPin{Version: dto.TargetVersion, Architecture: dto.TargetArch, SHA256: dto.TargetSHA256, Size: dto.TargetSize},
		UpgradeID:          dto.UpgradeID,
		OwnerID:            dto.OwnerID,
		ProbeID:            dto.ProbeID,
		StreamID:           dto.StreamID,
		RequestedBy:        dto.RequestedBy,
		BaselineGeneration: dto.BaselineGeneration,
	}
	helper := domain.ProbeBinaryPin{Version: dto.HelperVersion, Architecture: dto.HelperArch, SHA256: dto.HelperSHA256, Size: dto.HelperSize}
	if !intent.Valid() || !helperBindable(intent, helper) {
		return zeroIntent, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	return intent, helper, nil
}

// decodeProbeSystemdUpgradeJSON accepts only the canonical encoding
// EncodeProbeSystemdUpgradeFrame produces: every key exactly once in the fixed
// order, no aliases, escapes, duplicates, nesting or surrounding whitespace.
func decodeProbeSystemdUpgradeJSON(body []byte) (probeSystemdUpgradeDTO, bool) {
	var zero probeSystemdUpgradeDTO
	if len(body) == 0 || len(body) > MaxProbeSystemdUpgradeJSONSize || !utf8.Valid(body) {
		return zero, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var dto probeSystemdUpgradeDTO
	if err := dec.Decode(&dto); err != nil {
		return zero, false
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return zero, false
	}
	canonical, err := json.Marshal(dto)
	if err != nil || !bytes.Equal(canonical, body) {
		return zero, false
	}
	return dto, true
}

// helperBindable requires a complete helper pin for the same architecture the
// granted release was built for. A helper from another architecture cannot
// apply the release, so no grant is produced for it.
func helperBindable(intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin) bool {
	return helper.Valid() && helper.Architecture == intent.Target.Architecture
}

func systemdUpgradeTakeUint32(rest *[]byte) (uint32, bool) {
	if len(*rest) < 4 {
		return 0, false
	}
	n := binary.BigEndian.Uint32((*rest)[:4])
	*rest = (*rest)[4:]
	return n, true
}

// ProbeSystemdUpgradeGrantMessage binds the intent's own signed message to the
// exact helper build that may apply it. The domain message alone does not name
// the helper, and a generic signing oracle is deliberately not provided: only
// this fixed, domain-separated message is ever signed or accepted.
func ProbeSystemdUpgradeGrantMessage(intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin, nonce [32]byte) []byte {
	base := intent.SigningMessage(nonce)
	if len(base) == 0 || !helperBindable(intent, helper) {
		return nil
	}
	h := sha256.New()
	_, _ = h.Write([]byte("phoenix-systemd-upgrade-helper-grant-v1\x00"))
	_, _ = h.Write(base)
	_, _ = h.Write([]byte(helper.Version + "\n" + helper.Architecture + "\n" + helper.SHA256 + "\n" + strconv.FormatInt(helper.Size, 10)))
	return h.Sum(nil)
}

// EncodeProbeSystemdUpgradeGrantFrame writes the fixed magic and raw signature
// of a nonzero signature. The frame carries no request fields and no payload;
// the helper rebuilds the message from its own nonce and the decoded frame.
func EncodeProbeSystemdUpgradeGrantFrame(signature [64]byte) ([]byte, error) {
	if signature == ([64]byte{}) {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	frame := make([]byte, 0, ProbeSystemdUpgradeGrantFrameSize)
	frame = append(frame, systemdUpgradeGrantMagic...)
	return append(frame, signature[:]...), nil
}

// DecodeProbeSystemdUpgradeGrantFrame returns the raw signature of one exact
// frame. A decoded signature stays unverified until the helper checks it.
func DecodeProbeSystemdUpgradeGrantFrame(frame []byte) ([64]byte, error) {
	var signature [64]byte
	if len(frame) != ProbeSystemdUpgradeGrantFrameSize || string(frame[:len(systemdUpgradeGrantMagic)]) != systemdUpgradeGrantMagic {
		return signature, domain.ErrProbeBinaryStageWriteInput
	}
	copy(signature[:], frame[len(systemdUpgradeGrantMagic):])
	if signature == ([64]byte{}) {
		return [64]byte{}, domain.ErrProbeBinaryStageWriteInput
	}
	return signature, nil
}

// EncodeProbeSystemdUpgradeSwitchedLine renders the one fixed line the helper
// sends after the whole pinned payload arrived and the switch point is next.
func EncodeProbeSystemdUpgradeSwitchedLine() []byte { return []byte(systemdUpgradeSwitchedLine) }

// EncodeProbeSystemdUpgradeCommitLine renders the only reply that keeps the
// new release.
func EncodeProbeSystemdUpgradeCommitLine() []byte { return []byte(systemdUpgradeCommitLine) }

// EncodeProbeSystemdUpgradeRollbackLine renders the only reply that restores
// the previous release.
func EncodeProbeSystemdUpgradeRollbackLine() []byte { return []byte(systemdUpgradeRollbackLine) }

// EncodeProbeSystemdUpgradeStateLine renders the one final line for a valid
// outcome state. Any other value returns nil, so an unknown state can never be
// reported as a definite one.
func EncodeProbeSystemdUpgradeStateLine(state string) []byte {
	switch state {
	case ProbeSystemdUpgradeVerified:
		return []byte(systemdUpgradeVerifiedLine)
	case ProbeSystemdUpgradeRolledBack:
		return []byte(systemdUpgradeRolledBackLine)
	case ProbeSystemdUpgradeNotStarted:
		return []byte(systemdUpgradeNotStartedLine)
	case ProbeSystemdUpgradeUnknown:
		return []byte(systemdUpgradeUnknownLine)
	default:
		return nil
	}
}

// ParseProbeSystemdUpgradeStateLine accepts only the exact fixed outcome line
// and returns its state.
func ParseProbeSystemdUpgradeStateLine(line []byte) (string, error) {
	switch string(line) {
	case systemdUpgradeVerifiedLine:
		return ProbeSystemdUpgradeVerified, nil
	case systemdUpgradeRolledBackLine:
		return ProbeSystemdUpgradeRolledBack, nil
	case systemdUpgradeNotStartedLine:
		return ProbeSystemdUpgradeNotStarted, nil
	case systemdUpgradeUnknownLine:
		return ProbeSystemdUpgradeUnknown, nil
	default:
		return "", domain.ErrProbeBinaryStageWriteInput
	}
}

// ParseProbeSystemdUpgradeReplyLine accepts only the two exact decision lines
// and reports whether the new release is kept.
func ParseProbeSystemdUpgradeReplyLine(line []byte) (bool, error) {
	switch string(line) {
	case systemdUpgradeCommitLine:
		return true, nil
	case systemdUpgradeRollbackLine:
		return false, nil
	default:
		return false, domain.ErrProbeBinaryStageWriteInput
	}
}

// IsProbeSystemdUpgradeSwitchedLine reports whether line is exactly the
// switched line.
func IsProbeSystemdUpgradeSwitchedLine(line []byte) bool {
	return string(line) == systemdUpgradeSwitchedLine
}

// ReadProbeSystemdUpgradeLine reads one LF-terminated line of at most
// MaxProbeSystemdUpgradeLineSize bytes from r. It never buffers more than that,
// never splits a line and reports a short, oversized or unterminated stream as
// a shape error. Bytes after the line are left unread for the next reader.
func ReadProbeSystemdUpgradeLine(r io.Reader) ([]byte, error) {
	if imageSnapshotNil(r) {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	line := make([]byte, 0, MaxProbeSystemdUpgradeLineSize)
	var one [1]byte
	empty := 0
	for len(line) < MaxProbeSystemdUpgradeLineSize {
		n, err := r.Read(one[:])
		if n < 0 || n > 1 {
			return nil, errProbeSystemdUpgradeProtocol
		}
		if n == 1 {
			empty = 0
			line = append(line, one[0])
			if one[0] == '\n' {
				return line, nil
			}
		} else if err == nil {
			empty++
			if empty >= stageSendMaxEmpty {
				return nil, errProbeSystemdUpgradeProtocol
			}
		}
		if err != nil {
			return nil, errProbeSystemdUpgradeProtocol
		}
	}
	return nil, errProbeSystemdUpgradeProtocol
}
