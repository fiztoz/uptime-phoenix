package domain

// ProviderError is a notification provider's refusal, sorted by the sender that
// knows the provider. Whether a send is worth repeating depends on the answer's
// code, not on words that happen to be in its text.
type ProviderError struct {
	Code      string // one of the ErrCode constants
	Transient bool   // the same message may be accepted later
	Err       error
}

func (e *ProviderError) Error() string { return e.Err.Error() }

func (e *ProviderError) Unwrap() error { return e.Err }
