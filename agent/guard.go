package agent

// InputGuard политика входа, обязательная зависимость ядра. Политики нет —
// подставляется NilGuard явно: отсутствие входа в зависимостях остаётся ошибкой
// конфигурации, а не тихо отключённой защитой. Реализации правил поставляет
// приложение: объём, паттерны и метрики отклонений — его решения.
type InputGuard interface {
	Validate(string) error
}

// NilGuard ничего не проверяет: политика входа отключена осознанно.
type NilGuard struct{}

func (NilGuard) Validate(string) error { return nil }
