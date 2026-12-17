package llm

import (
	"fmt"
	"slices"
)

// возвращает объявленную цепочку пула в порядке обхода.
func (r Registry) ProviderChain(pool string) ([]string, error) {
	chain, ok := r.Pools[pool]
	if !ok {
		return nil, fmt.Errorf("unknown provider pool %q", pool)
	}
	return slices.Clone(chain), nil
}
