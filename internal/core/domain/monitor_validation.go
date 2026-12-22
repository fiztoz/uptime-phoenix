package domain

import (
	"fmt"
	"strconv"
	"strings"
)

// ValidateMonitorTiming requires the check timeout to be below the interval;
// otherwise checks overlap and a slow target is never reported in time
// (GitHub #118). Every way of creating or changing a monitor uses it.
func ValidateMonitorTiming(interval int, timeout float64) error {
	if timeout >= float64(interval) {
		return fmt.Errorf("timeout (%gs) must be less than interval (%ds)", timeout, interval)
	}
	return nil
}

// ValidateAcceptedStatusCodes accepts the patterns the HTTP checker matches:
// an exact code "301" or a range "200-299", with codes in 100-599 and
// low <= high. Anything else could never match (GitHub #118). Every way of
// creating or changing a monitor uses it.
func ValidateAcceptedStatusCodes(codes []string) error {
	parse := func(s string) (int, bool) {
		n, err := strconv.Atoi(s)
		return n, err == nil && n >= 100 && n <= 599
	}
	for _, rule := range codes {
		low, high, isRange := strings.Cut(rule, "-")
		lo, ok := parse(low)
		hi := lo
		if ok && isRange {
			hi, ok = parse(high)
		}
		if !ok || lo > hi {
			return fmt.Errorf("invalid accepted_statuscodes entry %q: use a code like \"301\" or a range like \"200-299\" within 100-599", rule)
		}
	}
	return nil
}
