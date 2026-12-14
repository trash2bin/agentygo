package core

// StartRequest открывает сессию. Часть контракта: собирается фронтом и проверяется ядром.
type StartRequest struct {
	FrontID string `json:"front_id"`
	UserID  string `json:"user_id"`
	// ConversationID продолжает существующую историю; пустое значение создаёт диалог.
	ConversationID string `json:"conversation_id,omitempty"`
	// SystemPrompt открывает диалог системным сообщением; пустая строка — сообщения нет.
	// Содержимое не проверяется guard-ом: это не пользовательский ввод.
	SystemPrompt string   `json:"system_prompt,omitempty"`
	Text         string   `json:"text"`
	Sources      []string `json:"sources"`
	// Budget готовый бюджет сессии; nil: ядро резолвит план пользователя.
	Budget *Budget `json:"budget,omitempty"`
	// Ephemeral сессия без диалога, истории и записи состояния; только с пустым ConversationID.
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// SessionRef адрес сессии, в которой исполняется вызов тула: идентификаторы выдаёт
// ядро при сборке набора тулов, модель на них не влияет.
type SessionRef struct {
	SessionID      string `json:"session_id"`
	UserID         string `json:"user_id"`
	ConversationID string `json:"conversation_id"`
}

// Session это ручка фронта на исполняющуюся сессию: идентификаторы плюс поток событий.
type Session struct {
	ID             string       `json:"id"`
	ConversationID string       `json:"conversation_id"`
	Events         <-chan Event `json:"-"`
}
