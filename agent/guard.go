package agent

// InputGuard политика входа, обязательная зависимость ядра.
type InputGuard interface {
	Validate(string) error
}

// NilGuard отключает проверку входа осознанно.
type NilGuard struct{}

func (NilGuard) Validate(string) error { return nil }
