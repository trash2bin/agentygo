package core

import "fmt"

// BudgetResource ресурс, по которому сессия исчерпала бюджет.
type BudgetResource string

const (
	ResourceTurns     BudgetResource = "turns"
	ResourceToolCalls BudgetResource = "tool_calls"
	ResourceCost      BudgetResource = "cost"
	ResourceDuration  BudgetResource = "duration"
)

// BudgetExhausted контролируемое исчерпание ресурса, а не сбой.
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
