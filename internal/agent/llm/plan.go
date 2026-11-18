// plan: разрешение запроса в упорядоченные цели (модель × провайдер) до отправки провайдеру.
package llm

import "fmt"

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
	return r.applyAffinity(request.ConversationID, request.SessionID, targets), nil
}

// Ставит последнюю успешную цель диалога первой, если она не в
// локдауне; остальные цели сохраняют исходный порядок. Это сортировка, а не
// запрет: прилипшая цель проваливается вниз обычными правилами, дедлока нет.
func (r *Router) applyAffinity(conversation, session string, targets []planTarget) []planTarget {
	if conversation == "" {
		return targets
	}
	r.mu.RLock()
	stick, ok := r.affinity.get(conversation)
	r.mu.RUnlock()
	if !ok || !r.affinityUsable(stick, session) {
		return targets
	}
	for i, target := range targets {
		if target.provider != stick.provider || target.model.ID != stick.model {
			continue
		}
		if r.isCoolingDown(target.spec, target.model.ID) {
			return targets
		}
		reordered := make([]planTarget, 0, len(targets))
		reordered = append(reordered, target)
		reordered = append(reordered, targets[:i]...)
		reordered = append(reordered, targets[i+1:]...)
		return reordered
	}
	return targets
}

// Внутри прогона заметка годна всегда — прогон длится минуты, а
// соседние турны не должны заново пробовать цель, от которой уже ушли. Между
// репликами заметка держится только пока жив prefix cache модели: срок объявляет
// сама модель в реестре, поэтому без объявления межрепличного прилипания нет.
func (r *Router) affinityUsable(stick affinityValue, session string) bool {
	if stick.session == session {
		return true
	}
	ttl, declared := r.cacheTTL[stick.model]
	if !declared {
		return false
	}
	return r.now().Sub(stick.updated) <= ttl
}

// обновляет прилипание диалога; вызывается только на успехе.
func (r *Router) setAffinity(conversation, session string, target planTarget) {
	if conversation == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	r.affinity.set(conversation, affinityValue{
		provider: target.provider,
		model:    target.model.ID,
		updated:  now,
		session:  session,
	})
	r.mu.Unlock()
}

func (r *Router) modelForProvider(provider, modelID string) (ModelSpec, bool) {
	model, ok := r.registry.Models[modelID]
	if !ok || model.Provider != provider {
		return ModelSpec{}, false
	}
	return model, true
}
