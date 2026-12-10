# Tasks

## 1. Форма опросника в core

- [x] 1.1 Заменить `Question`/`QuestionKind` на `FreeTextQuestion` и `ChoiceQuestion` (у выбора — непустой `options` и признак множественного выбора), `Interaction` получает два списка `free_text`/`choices`, `Reply`/`Answer` не меняются; проверка — `go build ./... && go test ./core`
- [x] 1.2 Обновить глубокую копию ожидания в `store/store.go` под два списка (варианты копируются отдельно от срезов); проверка — `go test ./store`
- [x] 1.3 Обновить фикстуры и тесты `core`, которые собирают опросник, под новую форму; проверка — `go test ./core -run 'Question|Interaction|Reply'`

## 2. Control-тул: схема без условности

- [x] 2.1 Перевести `AskUserInput` на два списка, удалить `JSONSchemaExtend` и `if/then`; проверка — `go test ./internal/control` и отсутствие `"if"`/`"then"`/`"oneOf"` в сгенерированной схеме
- [x] 2.2 Добавить шаблон текста отказа для повторяющегося идентификатора вопроса и функцию пакета `prompts` к нему; проверка — `go test ./prompts` (golden-тест видит новый текст)
- [x] 2.3 Проверять уникальность идентификаторов между списками в хендлере до объявления паузы: отказ возвращается результатом-ошибкой с текстом из промптов; проверка — тест в `internal/control`: повтор id даёт отказ, `SetPending` не вызван
- [x] 2.4 Дополнить `prompts/ask_user_description.tmpl` одной мыслью о том, что выбор идёт в `choices` с вариантами, а свободный текст — в `free_text`; проверка — `go test ./prompts`
- [x] 2.5 Перегенерировать снапшот `internal/control/testdata/ask_user.json` и просмотреть диффом, что обязательность `options` выражена обычным `required` у `choices`; проверка — `go test ./internal/control -update`, затем `go test ./internal/control`

## 3. Движок: ответ по двум спискам

- [x] 3.1 Переписать `validateReply` на два списка: правила выбора применяются к `choices`, правила текста — к `free_text`, ветка `switch` по `Kind` исчезает; проверка — `go test ./internal/agentengine -run Reply`
- [x] 3.2 Обновить тестовые сборщики опросника в `internal/agentengine` и тест возобновления после паузы; проверка — `go test ./internal/agentengine`

## 4. Пример и документация

- [x] 4.1 Обновить рендер опросника в `examples/basic/main.go` под два списка; проверка — `go build ./... && go vet ./...`
- [x] 4.2 Описать новую форму Interaction в `README.md` и добавить в release note предупреждение о запаркованных сессиях прошлой версии; проверка — раздел про `ask_user` в README соответствует коду примера

## 5. Гейт и объявление версии

- [x] 5.1 Прогнать `./scripts/check.sh` целиком и добиться зелёного прогона, включая `apidiff`
- [x] 5.2 Поднять `VERSION` до `v0.1.3` и объявить ломающее изменение маркером `BREAKING`; проверка — `./scripts/check.sh api` проходит с новой версией

## Workflow follow-up

- Архивация change'а после реализации: `openspec archive ask-user-choice-contract`.
- Потребителю (`safe-text2sql`) передать новую форму Interaction и снять обходной путь «вопросы только с вариантами».
