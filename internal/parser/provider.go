package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"market-agent/internal/agent/tools"
	"market-agent/internal/cache"
	"market-agent/internal/core"
)

type Client interface {
	Discover(context.Context, []string) ([]core.ToolDef, error)
	Execute(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

type CachedProvider struct {
	client  Client
	cache   cache.Cache
	ttl     time.Duration
	retries int
	timeout time.Duration
}

func NewCachedProvider(client Client, toolCache cache.Cache, ttl time.Duration) (*CachedProvider, error) {
	return NewCachedProviderWithRetry(client, toolCache, ttl, 3, 30*time.Second)
}

func NewCachedProviderWithRetry(
	client Client,
	toolCache cache.Cache,
	ttl time.Duration,
	retries int,
	timeout time.Duration,
) (*CachedProvider, error) {
	if client == nil || toolCache == nil {
		return nil, fmt.Errorf("parser client and cache are required")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("parser tool cache ttl must be positive")
	}
	if retries < 1 || timeout <= 0 {
		return nil, fmt.Errorf("parser retries and timeout must be positive")
	}
	return &CachedProvider{client: client, cache: toolCache, ttl: ttl, retries: retries, timeout: timeout}, nil
}

func (p *CachedProvider) Discover(ctx context.Context, markets []string) ([]core.ToolDef, error) {
	canonical := append([]string(nil), markets...)
	slices.Sort(canonical)
	canonical = slices.Compact(canonical)
	keyBytes, err := json.Marshal(canonical)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(keyBytes)
	key := "parser:tools:" + hex.EncodeToString(hash[:])
	if value, ok, err := p.cache.Get(ctx, key); err != nil {
		return nil, err
	} else if ok {
		var definitions []core.ToolDef
		if err := json.Unmarshal(value, &definitions); err == nil {
			return p.withToolTimeout(definitions), nil
		}
	}
	var definitions []core.ToolDef
	var lastErr error
	for attempt := 1; attempt <= p.retries; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, p.timeout)
		definitions, lastErr = p.client.Discover(attemptCtx, canonical)
		cancel()
		if lastErr == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt < p.retries {
			if err := wait(ctx, retryBackoff(attempt)); err != nil {
				return nil, err
			}
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	value, err := json.Marshal(definitions)
	if err != nil {
		return nil, err
	}
	if err := p.cache.Set(ctx, key, value, p.ttl); err != nil {
		return nil, err
	}
	return p.withToolTimeout(definitions), nil
}

// withToolTimeout задаёт тулам время худшего случая: ретраи и паузы известны только
// провайдеру. Ноль означает «время не объявлено», отрицательное «без ограничения»:
// такие объявления клиента не перетираются.
func (p *CachedProvider) withToolTimeout(definitions []core.ToolDef) []core.ToolDef {
	budget := int(p.toolBudget().Milliseconds())
	for i := range definitions {
		if definitions[i].TimeoutMillis == 0 {
			definitions[i].TimeoutMillis = budget
		}
	}
	return definitions
}

// toolBudget считает худший случай одного вызова: все попытки по таймауту плюс паузы.
func (p *CachedProvider) toolBudget() time.Duration {
	total := time.Duration(p.retries) * p.timeout
	for attempt := 1; attempt < p.retries; attempt++ {
		total += retryBackoff(attempt)
	}
	return total
}

func retryBackoff(attempt int) time.Duration {
	return time.Duration(attempt) * 100 * time.Millisecond
}

func (p *CachedProvider) Execute(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
	var output json.RawMessage
	var lastErr error
	for attempt := 1; attempt <= p.retries; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, p.timeout)
		output, lastErr = p.client.Execute(attemptCtx, name, arguments)
		cancel()
		if lastErr == nil {
			return output, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt < p.retries {
			if err := wait(ctx, retryBackoff(attempt)); err != nil {
				return nil, err
			}
		}
	}
	return nil, lastErr
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var _ tools.ToolProvider = (*CachedProvider)(nil)
