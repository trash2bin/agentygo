// Реестр сессии: какие тулы считаются control и что не регистрируется.
package control

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/trash2bin/agentygo/core"
)

func TestFinishIsNotRegistered(t *testing.T) {
	registry := newControlRegistry(t, &fakeSession{})
	if registry.IsControl("finish") {
		t.Fatal("finish must not be a control tool")
	}
	if _, err := registry.Execute(context.Background(), core.ToolCall{ID: "f1", Name: "finish", Arguments: json.RawMessage(`{"answer":"All set."}`)}); err == nil {
		t.Fatal("finish call must be rejected as unknown")
	}
}
