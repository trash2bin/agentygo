package llm

import (
	"fmt"
	"slices"
)

// ProviderChain строит цепочку пула в порядке объявления провайдеров: free —
// бесплатные, затем платные; paid — только платные. Реестры, собранные в коде,
// обходятся по имени провайдера.
func (r Registry) ProviderChain(pool string) ([]string, error) {
	if pool != "free" && pool != "paid" {
		return nil, fmt.Errorf("provider pool %q is not free or paid", pool)
	}
	chain := make([]string, 0, len(r.Providers))
	pools := []string{pool}
	if pool == "free" {
		pools = append(pools, "paid")
	}
	for _, poolName := range pools {
		for _, name := range r.providerNames() {
			if provider, ok := r.Providers[name]; ok && provider.Pool == poolName {
				chain = append(chain, name)
			}
		}
	}
	return chain, nil
}

func (r Registry) providerNames() []string {
	if len(r.providerOrder) > 0 {
		return r.providerOrder
	}
	names := make([]string, 0, len(r.Providers))
	for name := range r.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
