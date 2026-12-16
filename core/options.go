package core

// Options необязательные выключатели поведения ядра.
type Options struct {
	// DisableAskUser убирает control-тул ask_user из сессии.
	DisableAskUser bool `json:"disable_ask_user,omitempty"`
	// SkipInvalidProviderTools пропускает невалидный тул провайдера с логом вместо отказа старта.
	SkipInvalidProviderTools bool `json:"skip_invalid_provider_tools,omitempty"`
}
