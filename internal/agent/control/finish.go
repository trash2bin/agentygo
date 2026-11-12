package control

// FinishInput — аргументы finish: итоговый ответ сессии.
type FinishInput struct {
	Answer string `json:"answer" jsonschema:"minLength=1"`
}
