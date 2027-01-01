package notifier

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// maxProviderAnswer bounds how much of a provider's answer is read.
const maxProviderAnswer = 64 << 10

// providerStatusError reports an answer that is not a success.
func providerStatusError(provider string, resp *http.Response) error {
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderAnswer))
	return refusedWithStatus(resp.StatusCode, fmt.Errorf("%s status %d: %s", provider, resp.StatusCode, detail))
}

// refusedWithStatus sorts a refusal by its HTTP status. Only a status that blames the
// message or the credentials is final: a proxy in front of a restarting service can
// answer with any other.
func refusedWithStatus(status int, err error) error {
	refused := &domain.ProviderError{Code: domain.ErrCodeProviderError, Transient: true, Err: err}
	switch {
	case status == http.StatusTooManyRequests:
		refused.Code = domain.ErrCodeRateLimited
	case status == http.StatusRequestTimeout || status == http.StatusTooEarly:
		refused.Code = domain.ErrCodeNetworkTimeout
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		refused.Code, refused.Transient = domain.ErrCodeAuthFailed, false
	case status == http.StatusBadRequest:
		refused.Code, refused.Transient = domain.ErrCodeBadRequest, false
	case status >= 500:
		refused.Code = domain.ErrCodeProviderServerError
	}
	return refused
}

// refusedByMailServer sorts a mail server's answer. Only refused credentials are
// final: servers also answer 5xx to a sender they have limited for a while.
func refusedByMailServer(err error) error {
	var answer *textproto.Error
	if !errors.As(err, &answer) {
		return err
	}
	switch answer.Code {
	case 530, 534, 535, 538:
		return &domain.ProviderError{Code: domain.ErrCodeAuthFailed, Err: err}
	default:
		return &domain.ProviderError{Code: domain.ErrCodeProviderError, Transient: true, Err: err}
	}
}
