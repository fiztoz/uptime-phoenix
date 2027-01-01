package checker

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	probing "github.com/prometheus-community/pro-bing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/netguard"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// PingChecker performs ICMP ping checks using pro-bing.
type PingChecker struct{}

func init() { Register(PingChecker{}) }

func (PingChecker) Type() string { return "ping" }

func (PingChecker) Validate(config map[string]any) error {
	hostname, _ := config["hostname"].(string)
	if hostname == "" {
		return fmt.Errorf("hostname is required")
	}
	return nil
}

func (PingChecker) Check(ctx context.Context, config map[string]any) (ports.CheckResult, error) {
	hostname, _ := config["hostname"].(string)
	if hostname == "" {
		return ports.CheckResult{
			Status:  domain.StatusDown,
			Message: "hostname is required",
		}, nil
	}

	count := 3
	if c, ok := config["count"].(float64); ok && c > 0 {
		count = int(c)
	}

	timeoutSec := 10.0
	if t, ok := config["timeout"].(float64); ok && t > 0 {
		timeoutSec = t
	}

	// Create a context with the configured timeout.
	checkCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()

	pinger, err := probing.NewPinger(hostname)
	if err != nil {
		return ports.CheckResult{
			Status:  domain.StatusDown,
			Message: fmt.Sprintf("failed to create pinger: %v", err),
		}, nil
	}

	// NewPinger resolved the host; refuse the resolved address before any
	// packet is sent when the owner's outbound policy does not allow it.
	addr, ok := netip.AddrFromSlice(pinger.IPAddr().IP)
	if !ok {
		return ports.CheckResult{Status: domain.StatusDown, Message: "ping: could not resolve a target address"}, nil
	}
	if err := netguard.ForContext(ctx).Check(addr); err != nil {
		return ports.CheckResult{Status: domain.StatusDown, Message: fmt.Sprintf("ping refused: %v", err)}, nil
	}

	pinger.Count = count
	pinger.Timeout = time.Duration(timeoutSec * float64(time.Second))
	pinger.SetPrivileged(false)

	// A lost packet keeps the pinger waiting until the time is up. The replies
	// that did arrive still decide the result, so that is not a failure by itself.
	if err = pinger.RunWithContext(checkCtx); err != nil && !errors.Is(checkCtx.Err(), context.DeadlineExceeded) {
		return ports.CheckResult{
			Status:  domain.StatusDown,
			Message: fmt.Sprintf("ping failed: %v. On Linux try: sysctl -w net.ipv4.ping_group_range=\"0 2147483647\"", err),
		}, nil
	}

	stats := pinger.Statistics()
	latencyMs := stats.AvgRtt.Milliseconds()

	var msg string
	if stats.PacketsRecv > 0 {
		msg = fmt.Sprintf("sent=%d received=%d loss=%.1f%% min=%v avg=%v max=%v",
			stats.PacketsSent, stats.PacketsRecv, stats.PacketLoss,
			stats.MinRtt, stats.AvgRtt, stats.MaxRtt)
	} else {
		msg = fmt.Sprintf("sent=%d received=%d loss=%.1f%%",
			stats.PacketsSent, stats.PacketsRecv, stats.PacketLoss)
	}

	if stats.PacketsRecv == 0 {
		return ports.CheckResult{
			Status:    domain.StatusDown,
			LatencyMs: latencyMs,
			Message:   fmt.Sprintf("100%% packet loss - %s", msg),
		}, nil
	}

	return ports.CheckResult{
		Status:    domain.StatusUp,
		LatencyMs: latencyMs,
		Message:   msg,
	}, nil
}
