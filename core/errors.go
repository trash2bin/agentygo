package core

import "errors"

// Сентинелы контракта сессии: фронт различает отказы по ним.
var (
	ErrActiveSession         = errors.New("conversation already has an active session")
	ErrSessionNotFound       = errors.New("session not found")
	ErrSessionNotWaiting     = errors.New("session is not waiting for a reply")
	ErrReplyAlreadySubmitted = errors.New("reply already submitted")
	ErrSessionDetached       = errors.New("session is parked without an attached front: no event stream is available")
	ErrSessionOwned          = errors.New("session belongs to another user")
	ErrSessionFinished       = errors.New("session is already finished")
	ErrSessionExpired        = errors.New("parked session expired")
	ErrInvalidReply          = errors.New("reply has no valid single outcome")
	ErrConversationNotFound  = errors.New("conversation not found")
	ErrAdmissionFull         = errors.New("session admission capacity is exhausted")
)
