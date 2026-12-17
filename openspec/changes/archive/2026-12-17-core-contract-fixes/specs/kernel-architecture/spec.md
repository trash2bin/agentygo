# Spec Delta

## ADDED Requirements

### Requirement: Публичная поверхность пулов и типизированных событий
SHALL Публичная поверхность ядра включает типизированные поля событий (`core.BudgetEvent`, `core.WarningCode` с константами кодов), сентинел `core.ErrInvalidReply` (алиас в `agent`) и явные пулы провайдеров в реестре (`llm.Registry.Pools`); поле `ProviderSpec.Pool` из публичной поверхности удалено. Карта ядра (слои, публичная поверхность, точки замены) обновляется в том же изменении.

#### Scenario: Карта отражает типизированные события
- **WHEN** в `core.Event` появились поля `Budget` и `WarningCode`
- **THEN** карта ядра перечисляет `BudgetEvent` и `WarningCode` в публичной поверхности `core`

#### Scenario: Карта отражает пулы реестра
- **WHEN** пулы провайдеров объявляются секцией `pools` реестра
- **THEN** карта ядра описывает `Registry.Pools` и не упоминает удалённое поле `ProviderSpec.Pool`
