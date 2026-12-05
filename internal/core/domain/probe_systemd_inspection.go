package domain

// Systemd inspection states describe fixed files at inspection time. They do
// not assert that systemd loaded the unit or the running probe enrolled.
const (
	ProbeFileVerified = "verified"
	ProbeFileMissing  = "missing"
	ProbeFileMismatch = "mismatch"
)

// ProbeSystemdFiles records comparisons against the staged helper pin and
// the immutable install's runtime, ownership marker and configured unit.
type ProbeSystemdFiles struct{ Helper, Runtime, Marker, Unit string }

// Valid allows only complete observations. A failed SSH exchange has no report.
func (f ProbeSystemdFiles) Valid() bool {
	for _, state := range []string{f.Helper, f.Runtime, f.Marker, f.Unit} {
		if state != ProbeFileVerified && state != ProbeFileMissing && state != ProbeFileMismatch {
			return false
		}
	}
	return true
}
