package fault

import (
	"time"
	"zcode2api/internal/server/shared"
)

// Describes the model POST only. Verification and other preparatory calls
// can fail without submitting a generation.
type InferenceOutcome string

const (
	InferenceNotSent  InferenceOutcome = "not_sent"
	InferenceRejected InferenceOutcome = "rejected"
	InferenceUnknown  InferenceOutcome = "unknown"
	InferenceStarted  InferenceOutcome = "started"
)

type Failure struct {
	Status              int
	Code, Kind, Message string
	Retryable           bool
	InferenceOutcome    InferenceOutcome `json:"-"`
	SharedRestriction   bool             `json:"-"` // The refusal applies beyond a single account.
	ProxyFailover       bool
	VerifyCode          string
	Detail              shared.M
	RetryAfter          time.Duration
	Attempts            int
	CooldownRecorded    bool `json:"-"`
	LocalOnly           bool `json:"-"` // Generated locally without new upstream evidence.
}

func (e *Failure) Error() string { return e.Message }

func (e *Failure) CanReplayInference() bool {
	return !e.SharedRestriction && (e.InferenceOutcome == InferenceNotSent || e.InferenceOutcome == InferenceRejected)
}

func (e *Failure) GatewayAdmissionFailure() bool {
	return e != nil && e.LocalOnly && (e.Kind == "key_denied" || e.Code == "gateway_storage_unavailable")
}

func Invalid(s string) error {
	return &Failure{Status: 400, Code: "unsupported_request", Kind: "invalid", Message: s}
}
