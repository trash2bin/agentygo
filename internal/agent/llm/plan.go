// plan: разрешение запроса в упорядоченные цели (модель × провайдер) до отправки провайдеру.
package llm

import (
	"fmt"
	"time"
)

// planTarget: одна цель попытки.
type planTarget struct {
	provider string
	spec     ProviderSpec
	client   Client
	model    ModelSpec
}

// affinityValue: последняя успешная цель сессии и когда обновлена.
type affinityValue struct {
	provider string
	model    string
	updated  time.Time
}

// affinityTTL ограничивает жизнь записи прилипания: активная сессия
// продлевает её каждым успешным турном, брошенная отваливается. Кеш
// провайдера живёт ~5 минут, поэтому потеря прилипания после паузы
// дольше TTL ничего не стоит.
const affinityTTL = 30 * time.Minute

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
	return r.applyAffinity(request.SessionID, targets), nil
}

// applyAffinity ставит последнюю успешную цель сессии первой, если она не в
// локдауне; остальные цели сохраняют исходный порядок. Это сортировка, а не
// запрет: прилипшая цель проваливается вниз обычными правилами, дедлока нет.
func (r *Router) applyAffinity(session string, targets []planTarget) []planTarget {
	if session == "" {
		return targets
	}
	r.mu.RLock()
	stick, ok := r.affinity[session]
	r.mu.RUnlock()
	if !ok {
		return targets
	}
	if r.now().Sub(stick.updated) > affinityTTL {
		r.mu.Lock()
		// повторная проверка под write-локом: параллельный setAffinity мог
		// обновить запись между чтением и удалением — удаляем только если
		// это всё ещё та же просроченная запись
		// повторная проверка под write-локом: параллельный setAffinity мог
		// обновить запись между чтением и удалением — удаляем только если
		// это всё ещё та же просроченная запись
		if current, ok := r.affinity[session]; ok && current.updated == stick.updated && r.now().Sub(current.updated) > affinityTTL {
			delete(r.affinity, session)
		}
		r.mu.Unlock()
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

// setAffinity обновляет прилипание сессии; вызывается только на успехе.
// Записи старше affinityTTL выкидываются лениво при записи — карта не растёт
// без ограничения в долгоживущем процессе.
func (r *Router) setAffinity(session string, target planTarget) {
	if session == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	for id, entry := range r.affinity {
		if now.Sub(entry.updated) > affinityTTL {
			delete(r.affinity, id)
		}
	}
	r.affinity[session] = affinityValue{provider: target.provider, model: target.model.ID, updated: now}
	r.mu.Unlock()
}

// modelForProvider: модель провайдера, только если провайдер её объявляет.
func (r *Router) modelForProvider(provider, modelID string) (ModelSpec, bool) {
	model, ok := r.registry.Models[modelID]
	if !ok || model.Provider != provider {
		return ModelSpec{}, false
	}
	return model, true
}
