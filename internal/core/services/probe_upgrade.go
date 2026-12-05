package services

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ProbeUpgradeService runs a newly admitted install-specific upgrade exactly once.
// An observer, retrying request or replacement API process cannot dispatch it.
type ProbeUpgradeService struct {
	store  ports.ProbeUpgradeJournal
	ssh    ports.ProbeUpgradeTransport
	target domain.ProbeBinaryPin
	owner  string
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
}

// NewProbeUpgradeService binds the hub-pinned target; no target bytes, path,
// shell command or network location may be selected by the HTTP caller.
func NewProbeUpgradeService(ctx context.Context, store ports.ProbeUpgradeJournal, ssh ports.ProbeUpgradeTransport, target domain.ProbeBinaryPin, owner string, capacity int) (*ProbeUpgradeService, error) {
	if ctx == nil || binaryStageAuthorizationNil(store) || binaryStageAuthorizationNil(ssh) || !target.Valid() || !domain.ValidProbeOperationID(owner) || capacity < 1 || capacity > 4 {
		return nil, domain.ErrValidation
	}
	life, cancel := context.WithCancel(ctx)
	return &ProbeUpgradeService{ctx: life, cancel: cancel, store: store, ssh: ssh, target: target, owner: owner, slots: make(chan struct{}, capacity)}, nil
}

// Submit returns the committed receipt; only a fresh queued row at this owner
// transfers an in-memory key copy to a bounded worker.
func (s *ProbeUpgradeService) Submit(ctx context.Context, probe, id, version string, key []byte, actor int64) (*domain.ProbeUpgradeOperation, error) {
	if s == nil || ctx == nil || !domain.ValidHubID(probe) || probe == domain.LocalProbeID || !domain.ValidProbeOperationID(id) || actor <= 0 || len(key) == 0 || len(key) > domain.MaxProbeInstallPrivateKeySize {
		return nil, domain.ErrValidation
	}
	fp, err := s.ssh.DeploymentFingerprint(ctx, key)
	if err != nil {
		return nil, domain.ErrProbeSSHInput
	}
	retry := func(fallback error) (*domain.ProbeUpgradeOperation, error) {
		old, e := s.store.Observe(ctx, probe, id)
		if errors.Is(e, ports.ErrNotFound) {
			return nil, fallback
		}
		if e != nil {
			return nil, e
		}
		if old == nil || !old.Intent.Valid() || old.Intent.ProbeID != probe || old.Intent.UpgradeID != id || old.Intent.RequestedBy != actor || old.Intent.Stage.Identity.ClientKeyFingerprint != fp || old.Intent.Target.Version != version {
			return nil, ports.ErrConflict
		}
		return old, nil
	}
	if version != s.target.Version {
		return retry(ports.ErrConflict)
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, domain.ErrProbeInstallClosed
	}
	select {
	case s.slots <- struct{}{}:
		s.wg.Add(1)
		s.mu.Unlock()
	default:
		s.mu.Unlock()
		return retry(domain.ErrProbeInstallBusy)
	}
	release := func() { <-s.slots; s.wg.Done() }
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()
	op, fresh, err := s.store.Start(ctx, domain.ProbeUpgradeStart{ProbeID: probe, UpgradeID: id, Target: s.target, OwnerID: s.owner, RequestedBy: actor, ClientFingerprint: fp})
	if err != nil {
		return nil, err
	}
	if op == nil || !op.Intent.Valid() || op.Intent.ProbeID != probe || op.Intent.UpgradeID != id || op.Intent.Target != s.target || op.Intent.RequestedBy != actor || op.Intent.Stage.Identity.ClientKeyFingerprint != fp {
		return nil, domain.ErrInternal
	}
	if !fresh {
		return op, nil
	}
	if op.Intent.OwnerID != s.owner || op.State != "queued" {
		return nil, domain.ErrInternal
	}
	k := append([]byte(nil), key...)
	launched = true
	go func(i domain.ProbeUpgradeIntent) { defer release(); defer clear(k); s.run(i, k) }(op.Intent)
	return op, nil
}
func (s *ProbeUpgradeService) run(i domain.ProbeUpgradeIntent, k []byte) {
	ctx, cancel := context.WithTimeout(s.ctx, 6*time.Minute)
	defer cancel()
	outcome := s.ssh.Apply(ctx, i, k, func(c context.Context, n [32]byte) error { return s.store.Consume(c, i, n) }, func(c context.Context) error {
		verify, stop := context.WithTimeout(c, 90*time.Second)
		defer stop()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			err := s.store.Confirm(verify, i)
			if err == nil || !errors.Is(err, ports.ErrConflict) {
				return err
			}
			select {
			case <-verify.Done():
				return verify.Err()
			case <-tick.C:
			}
		}
	})
	end, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	_ = s.store.Finish(end, i, outcome) // No acknowledgement: expiry conservatively closes the row. Never resend.
}

// Observe reconciles the deadline only. It never opens SSH or needs a key.
func (s *ProbeUpgradeService) Observe(ctx context.Context, probe, id string) (*domain.ProbeUpgradeOperation, error) {
	if s == nil || ctx == nil || !domain.ValidHubID(probe) || probe == domain.LocalProbeID || !domain.ValidProbeOperationID(id) {
		return nil, domain.ErrValidation
	}
	return s.store.Observe(ctx, probe, id)
}

// Close rejects new workers, cancels open SSH exchanges and joins admitted work.
func (s *ProbeUpgradeService) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
