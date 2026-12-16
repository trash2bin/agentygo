package agentengine

import (
	"errors"

	"github.com/trash2bin/agentygo/core"
)

// stopCause помечает ошибку причиной остановки там, где она возникла.
type stopCause struct {
	reason core.StopReason
	err    error
}

func (c *stopCause) Error() string { return c.err.Error() }

func (c *stopCause) Unwrap() error { return c.err }

func tagStop(reason core.StopReason, err error) error {
	if err == nil {
		return nil
	}
	return &stopCause{reason: reason, err: err}
}

func tagStorage(err error) error { return tagStop(core.StopReasonStorageError, err) }

func tagLLM(err error) error { return tagStop(core.StopReasonLLMError, err) }

func classifyStopReason(status core.SessionStatus, runErr error) (core.StopReason, core.BudgetResource) {
	if status == core.StatusSucceeded {
		return core.StopReasonCompleted, ""
	}
	var exhausted *core.BudgetExhausted
	if errors.As(runErr, &exhausted) {
		return core.StopReasonBudget, exhausted.Resource
	}
	if status == core.StatusCancelled {
		return core.StopReasonCancelled, ""
	}
	var tagged *stopCause
	if errors.As(runErr, &tagged) {
		return tagged.reason, ""
	}
	return core.StopReasonInternalError, ""
}
