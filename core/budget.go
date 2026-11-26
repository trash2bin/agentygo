package core

import "fmt"

// BudgetResource идёт в причину завершения сессии, поэтому это часть контракта.
type BudgetResource string

const (
	ResourceTurns     BudgetResource = "turns"
	ResourceToolCalls BudgetResource = "tool_calls"
	ResourceCost      BudgetResource = "cost"
	ResourceDuration  BudgetResource = "duration"
)

// BudgetExhausted это контролируемое исчерпание ресурса: сессия финализируется с причиной, а не как сбой.
type BudgetExhausted struct {
	Resource BudgetResource
}

func (e *BudgetExhausted) Error() string {
	switch e.Resource {
	case ResourceCost:
		return "session cost budget exhausted"
	case ResourceDuration:
		return "session duration budget exhausted"
	case ResourceToolCalls:
		return "session tool calls budget exhausted"
	}
	return fmt.Sprintf("session %s budget exhausted", e.Resource)
}
