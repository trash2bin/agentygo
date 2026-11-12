// plan: разрешение запроса в упорядоченные цели (модель × провайдер) до отправки провайдеру.
package llm

import (
	"fmt"
)

// planTarget: одна цель попытки.
type planTarget struct {
	provider string
	spec     ProviderSpec
	client   Client
	model    ModelSpec
}

// plan валидирует модели и пул запроса и строит цели: модели запроса в порядке
// объявления × провайдеры цепочки пула, объявляющие модель и имеющие клиент.
// Провайдер без клиента или без такой модели целей не даёт и ошибкой не считается.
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
	chain, err := r.registry.ProviderChain(request.Pool)
	if err != nil {
		return nil, err
	}
	var targets []planTarget
	for _, modelID := range modelIDs {
		for _, providerName := range chain {
			client, hasClient := r.clients[providerName]
			if !hasClient {
				continue
			}
			model, served := r.modelForProvider(providerName, modelID)
			if !served {
				continue
			}
			targets = append(targets, planTarget{
				provider: providerName,
				spec:     r.registry.Providers[providerName],
				client:   client,
				model:    model,
			})
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no provider in pool %q serves models %v", request.Pool, modelIDs)
	}
	return targets, nil
}

// modelForProvider: модель провайдера, только если провайдер её объявляет.
func (r *Router) modelForProvider(provider, modelID string) (ModelSpec, bool) {
	model, ok := r.registry.Models[modelID]
	if !ok || model.Provider != provider {
		return ModelSpec{}, false
	}
	return model, true
}
