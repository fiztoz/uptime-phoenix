package checker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/netguard"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// classifyFailure maps a transport error to its failure class. It returns the
// zero value for an error it does not recognize: a wrong reason is worse than
// none.
func classifyFailure(err error) domain.CheckFailure {
	return domain.CheckFailure{Class: failureClass(err)}
}

func failureClass(err error) domain.FailureClass {
	if err == nil {
		return ""
	}
	if errors.Is(err, netguard.ErrBlocked) {
		return domain.FailureBlocked
	}
	var op *net.OpError
	isOp := errors.As(err, &op)
	// net/http reports a failed proxy hop as "proxyconnect" or "socks connect",
	// whatever went wrong on the way to the proxy.
	if isOp && (op.Op == "proxyconnect" || strings.HasPrefix(op.Op, "socks")) {
		return domain.FailureProxy
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return domain.FailureTimeout
	}
	var lookup *net.DNSError
	if errors.As(err, &lookup) {
		return domain.FailureDNS
	}
	if isTLSFailure(err) || isOp && (op.Op == "remote error" || op.Op == "local error") {
		return domain.FailureTLS
	}
	if isOp || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return domain.FailureConnect
	}
	return ""
}

func isTLSFailure(err error) bool {
	var (
		verification *tls.CertificateVerificationError
		record       tls.RecordHeaderError
		authority    x509.UnknownAuthorityError
		hostname     x509.HostnameError
		invalid      x509.CertificateInvalidError
	)
	return errors.Is(err, http.ErrSchemeMismatch) || errors.As(err, &verification) || errors.As(err, &record) || errors.As(err, &authority) ||
		errors.As(err, &hostname) || errors.As(err, &invalid)
}
