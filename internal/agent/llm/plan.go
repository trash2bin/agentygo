// plan: разрешение запроса в упорядоченные цели (провайдер × модель) до отправки провайдеру.
package llm

import (
	"fmt"
	"slices"
)

// planTarget: одна цель попытки; err несёт статическую ошибку планирования,
// она попадает в итоговый список ошибок в порядке исполнения.
type planTarget struct {
	provider string
	spec     ProviderSpec
	client   Client
	model    ModelSpec
	err      error
}

// plan валидирует модели запроса и строит цели: цепочка провайдеров для каждой
// модели, дедупликация пар (провайдер, модель). Провайдер без клиента или без
// подходящей модели даёт статическую ошибку вместо цели.
func (r *Router) plan(request Request) ([]planTarget, error) {
	if _, ok := r.registry.Models[request.Model]; !ok {
		return nil, fmt.Errorf("unknown model %q", request.Model)
	}
	modelIDs := []string{request.Model}
	seenModels := map[string]struct{}{request.Model: {}}
	for _, fallback := range request.ModelFallbacks {
		if _, ok := r.registry.Models[fallback]; !ok {
			return nil, fmt.Errorf("unknown fallback model %q", fallback)
		}
		if _, exists := seenModels[fallback]; exists {
			continue
		}
		seenModels[fallback] = struct{}{}
		modelIDs = append(modelIDs, fallback)
	}
	type pair struct{ provider, model string }
	var targets []planTarget
	seenPairs := map[pair]struct{}{}
	for _, modelID := range modelIDs {
		selectedModel := r.registry.Models[modelID]
		chain := request.ProviderChain
		if len(chain) == 0 {
			chain = []string{selectedModel.Provider}
		}
		for _, providerName := range chain {
			providerSpec, exists := r.registry.Providers[providerName]
			client, hasClient := r.clients[providerName]
			if !exists || !hasClient {
				targets = append(targets, planTarget{err: fmt.Errorf("provider %q is not configured", providerName)})
				continue
			}
			providerModel, err := r.modelForProvider(providerName, modelID, modelIDs)
			if err != nil {
				targets = append(targets, planTarget{err: err})
				continue
			}
			key := pair{providerName, providerModel.ID}
			if _, seen := seenPairs[key]; seen {
				continue
			}
			seenPairs[key] = struct{}{}
			targets = append(targets, planTarget{
				provider: providerName,
				spec:     providerSpec,
				client:   client,
				model:    providerModel,
			})
		}
	}
	return targets, nil
}

// modelForProvider: запрошенная модель, если она принадлежит провайдеру, иначе
// первая модель запроса для него, иначе первая объявленная модель провайдера
// (порядок конфига; отсортированные id для реестров, собранных в коде).
func (r *Router) modelForProvider(provider, requested string, candidates []string) (ModelSpec, error) {
	model := r.registry.Models[requested]
	if model.Provider == provider {
		return model, nil
	}
	for _, id := range candidates {
		if candidate := r.registry.Models[id]; candidate.Provider == provider {
			return candidate, nil
		}
	}
	order := r.registry.modelOrder
	if len(order) == 0 {
		order = make([]string, 0, len(r.registry.Models))
		for id := range r.registry.Models {
			order = append(order, id)
		}
		slices.Sort(order)
	}
	for _, id := range order {
		if candidate, ok := r.registry.Models[id]; ok && candidate.Provider == provider {
			return candidate, nil
		}
	}
	return ModelSpec{}, fmt.Errorf("provider %q has no configured model", provider)
}
