# Spec Delta

## REMOVED Requirements

### Requirement: Control-тулзы агента

## ADDED Requirements

### Requirement: Control-тул агента
SHALL Агент предоставляет собственный control-тул `ask_user`: формирует Interaction с опросником и приостанавливает сессию. Он исполняется внутри процесса, без внешних вызовов.

#### Scenario: Вызов ask_user
- **WHEN** модель вызвала ask_user с описанием опросника
- **THEN** фронту уходит Interaction, сессия приостанавливается в ожидании Reply
