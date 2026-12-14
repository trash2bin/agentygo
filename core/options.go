package core

// Options необязательные выключатели поведения ядра.
type Options struct {
	// DisableAskUser убирает control-тул ask_user из сессии.
	DisableAskUser bool
	// SkipInvalidProviderTools пропускает невалидный тул провайдера с логом вместо отказа старта.
	SkipInvalidProviderTools bool
}
