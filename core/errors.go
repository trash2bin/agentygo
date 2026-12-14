package core

import "errors"

// Сентинелы контракта сессии: по ним фронт различает отказы, поэтому они живут
// рядом с типами, а не в пакете, который их возвращает.
var (
	ErrActiveSession         = errors.New("conversation already has an active session")
	ErrSessionNotFound       = errors.New("session not found")
	ErrSessionNotWaiting     = errors.New("session is not waiting for a reply")
	ErrReplyAlreadySubmitted = errors.New("reply already submitted")
	ErrSessionDetached       = errors.New("session is parked without an attached front: no event stream is available")
	ErrSessionOwned          = errors.New("session belongs to another user")
	ErrSessionFinished       = errors.New("session is already finished: nothing to attach to")
	ErrSessionExpired        = errors.New("parked session expired")
	ErrConversationNotFound  = errors.New("conversation not found")
	ErrAdmissionFull         = errors.New("session admission capacity is exhausted")
)
