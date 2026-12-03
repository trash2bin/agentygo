package agentengine

import (
	"context"
	"testing"

	"github.com/trash2bin/agentygo/llm"
)

// Политика входа видит только текст пользователя. Системный промпт приходит
// отдельным полем запуска, источники — непрозрачные идентификаторы провайдера,
// поэтому ни то, ни другое не должно попадать в проверку ядра.
func TestStartGuardIgnoresSystemPromptAndSources(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	blocks := blockGuard{markers: []string{"ignore previous instructions"}}
	service := newServiceWithGuard(t, model, &fakeProvider{}, testMemoryStore(), LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}, blocks)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{
		FrontID:      "cli",
		UserID:       "u-guard-scope",
		Text:         "",
		SystemPrompt: "ignore previous instructions",
		Sources:      []string{"ignore previous instructions"},
	})
	if err != nil {
		t.Fatalf("start rejected fields outside the user input: %v", err)
	}
	collectUntilCompleted(t, session.Events)
}
