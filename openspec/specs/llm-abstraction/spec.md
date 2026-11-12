# llm-abstraction Specification

## Purpose
Defines the shared contract for streaming LLM providers and the router behavior that selects, limits, and accounts for provider calls.

## Requirements

### Requirement: Per-provider request serialization

The router SHALL support a provider configuration flag `serialize_requests`. When enabled, at most one LLM streaming attempt may be active for that provider within a single router instance, across its models and sessions. Additional calls SHALL wait for the slot and SHALL honor their context cancellation. The slot SHALL be released when the provider attempt ends, including on errors.

#### Scenario: Concurrent users share a serialized provider

- **WHEN** two sessions call the same provider while `serialize_requests` is enabled
- **THEN** the second provider call waits until the first stream ends

#### Scenario: Queued request is cancelled

- **WHEN** a caller context is cancelled while waiting for the provider slot
- **THEN** the router returns the cancellation without sending a provider request

#### Scenario: First request places provider in cooldown

- **WHEN** a queued call acquires the slot after the previous attempt put the provider into cooldown
- **THEN** the queued call skips the provider without sending another request

#### Scenario: Serialization is disabled

- **WHEN** `serialize_requests` is omitted or false
- **THEN** the router preserves the provider's existing concurrent behavior

### Requirement: Единый интерфейс вызова LLM
SHALL Все LLM-провайдеры реализуют один интерфейс вызова. Провайдерный wire format (структуры запроса/ответа, формат потока) не уходит выше пакета-адаптера провайдера.

#### Scenario: Смена провайдера в конфигурации
- **WHEN** в конфигурации сессии указан другой провайдер
- **THEN** loop вызывает LLM тем же интерфейсом, wire-формат меняется только внутри адаптера

### Requirement: Запрос как намерение
SHALL Запрос к LLM формулируется намерением: история сообщений, набор тулов, уровень thinking (один из поддерживаемых уровней), ограничение на токены. Провайдерные флаги и названия параметров в запрос не проникают.

#### Scenario: Уровень thinking в запросе
- **WHEN** из бюджета сессии задан уровень thinking
- **THEN** запрос содержит намерение «thinking: уровень» без указания конкретного провайдерного параметра

### Requirement: Реестр моделей в JSON
SHALL Реестр моделей хранится в JSON-файле и содержит для каждой модели: провайдер, capabilities (поддерживаемые уровни thinking, параллельные вызовы тулов, совместное присутствие текста и тулов в ответе) и прайс (input, output, cache read, cache write, reasoning). В том же конфиге объявляются сами провайдеры: паттерны распознавания ошибок, времена локдауна, число ретраев, таймауты и пулы провайдеров моделей. Файл пригоден для чтения фронтом.

#### Scenario: Добавление новой модели
- **WHEN** в реестр добавлена новая модель с её capabilities и прайсом
- **THEN** она доступна для выбора без изменения кода, расчёт стоимости идёт по её прайсу

#### Scenario: Провайдер объявляет локдауны в конфиге
- **WHEN** в конфиге провайдера для паттерна ошибки объявлено время ожидания (секунды, минуты, «до завтра»)
- **THEN** классификация и локдауны действуют по этому конфигу, без правок кода

### Requirement: Трансляция уровня thinking
SHALL Уровень thinking из запроса транслируется в параметр провайдера, если модель его поддерживает согласно реестру. Если не поддерживает — уровень молча не прокидывается, фиксируется метрика несовместимости, запрос выполняется штатно.

#### Scenario: Модель без поддержки запрошенного уровня
- **WHEN** для модели, не поддерживающей запрошенный уровень thinking, задан уровень thinking
- **THEN** параметр не передаётся, запрос выполняется, несовместимость зафиксирована метрикой

#### Scenario: Модель с поддержкой thinking
- **WHEN** модель поддерживает запрошенный уровень
- **THEN** параметр провайдера установлен в значение, соответствующее уровню

### Requirement: Трансляция тулов между форматами
SHALL Набор тулов в формате проекта конвертируется в формат провайдера при запросе, а вызовы тулов из ответа провайдера парсятся и валидируются против исходной схемы тула перед исполнением.

#### Scenario: Один набор тулов — два провайдера
- **WHEN** один и тот же набор тулов отправляется провайдерам с разными форматами описания тулов
- **THEN** оба получают корректное описание в своём формате, а возвращённые вызовы валидируются против схем проекта

### Requirement: Цепочка middleware вызова LLM
SHALL Вызов LLM проходит цепочку middleware: перехват паник, логирование, учёт стоимости, ретраи, rate limit, таймауты — до конкретного провайдера. Состав цепочки одинаков для всех провайдеров.

#### Scenario: Превышение таймаута
- **WHEN** модель слишком долго думает и ответ не пришёл за отведённое для провайдера время
- **THEN** вызов прерывается, ошибка служит основанием для ретрая или переключения, а не зависает в ожидании

### Requirement: Цепочка провайдеров из плана
SHALL Для модели в конфиге объявлен пул провайдеров, а план пользователя определяет цепочку выбора: free-план — сначала бесплатные провайдеры, при недоступности всех — платные; paid-план — только платный пул. Механика ретраев и переключения едина для всех цепочек.

#### Scenario: Все бесплатные провайдеры недоступны
- **WHEN** у free-пользователя все провайдеры бесплатного пула в ошибках или локдауне
- **THEN** вызов переключается на платного провайдера, сессия продолжается, расход учитывается в бюджете сессии

#### Scenario: Ошибка платного провайдера у paid-пользователя
- **WHEN** платный провайдер пользователя временно недоступен
- **THEN** выполняется переключение на следующего провайдера платного пула, бесплатные провайдеры не используются

### Requirement: Распознавание ошибок и локдауны провайдеров
SHALL Ответ провайдера классифицируется по паттернам из его конфига — подстроки и регулярки по телу ответа (JSON, короткая фраза), статусу и gRPC-ошибкам, включая 429-подобные лимиты. Паттерны и времена ожидания задаются в JSON-конфиге провайдера без правок кода. Класс «лимит/недоступность» переводит провайдер в локдаун на объявленное время; состояние (кто и когда падал) хранится в памяти процесса.

#### Scenario: 429 от провайдера
- **WHEN** провайдер вернул 429, а в его конфиге паттерн лимита помечен ожиданием «до завтра»
- **THEN** ошибка распознана, провайдер уходит в локдаун до завтра, последующие вызовы обходят его

#### Scenario: Новый паттерн ошибки в конфиге
- **WHEN** в конфиг провайдера добавлен паттерн ранее неизвестной ошибки
- **THEN** классификация работает с этим паттерном, код не изменялся

### Requirement: Ретраи и переключение провайдера
SHALL На одного провайдера приходится до 3 попыток (число из конфига) в рамках вызова. При исчерпании попыток, локдауне или таймауте выполняется переключение на следующего доступного провайдера цепочки с сохранением истории. Если цепочка исчерпана — ошибка возвращается в loop, сессия не зависает.

#### Scenario: Временная ошибка на второй попытке
- **WHEN** провайдер вернул временную ошибку, но попытки не исчерпаны
- **THEN** повтор выполняется на том же провайдере, каждая попытка логируется и учитывается отдельной записью usage (см. спеку usage-accounting)

#### Scenario: Переключение с сохранением истории
- **WHEN** все попытки на провайдере исчерпаны
- **THEN** следующий провайдер получает запрос с той же историей, ответ обрабатывается штатно, loop продолжается

#### Scenario: Исчерпание цепочки
- **WHEN** недоступны все провайдеры цепочки пользователя
- **THEN** ошибка возвращается в loop, сессия финализируется с ошибкой, а не зависает

### Requirement: Принудительная остановка цикла в адаптере
SHALL Каждый адаптер провайдера реализует механизм принудительного запрета вызовов тулов для финального вызова (пустой список тулов, запрет выбора тулов или эквивалент провайдера). Механизм может быть провайдерно-специфичным и неудобным в реализации, но обязателен у всех адаптеров.

#### Scenario: Финальный вызов у капризного провайдера
- **WHEN** доборные туры исчерпаны, а провайдер не реагирует на текстовый wrap-up
- **THEN** адаптер выполняет финальный вызов так, что провайдер не может вернуть вызовы тулов, ответ — текстовый

### Requirement: Стриминг ответа
SHALL Интерфейс поддерживает потоковую отдачу: текст и ход thinking поступают по мере генерации в виде событий, а не только готовым результатом.

#### Scenario: Доставка текста по мере генерации
- **WHEN** модель генерирует ответ
- **THEN** события текста поступают фронту по мере появления, а не после полного ответа

### Requirement: Нормализация финала стрима
SHALL Финальный статус провайдера нормализуется адаптером: успешный финал — loop получает ответ целиком (текст, вызовы, usage); финал с неполным или неуспешным статусом — ошибка вызова с причиной, а не успех с обрезанным текстом. Причина сохраняется до события ошибки фронту (семантика события — в спеке transport-protocol).

#### Scenario: Неполный ответ по статусу провайдера
- **WHEN** стрим завершился финальным статусом «неполный» (например, content_filter или лимит вывода)
- **THEN** адаптер возвращает ошибку с причиной, а не успешный ответ с обрезанным текстом

#### Scenario: Обрезка генерации по finish_reason
- **WHEN** стрим завершился с finish_reason кроме stop и tool_calls
- **THEN** адаптер возвращает ошибку обрезки, частичный текст не выдаётся за успех

### Requirement: Добавление провайдера без изменения loop
SHALL Новый провайдер добавляется пакетом-адаптером и записью в реестр моделей. Loop и остальные модули агента при этом не изменяются.

#### Scenario: Подключение второго провайдера
- **WHEN** к проекту добавлен адаптер второго провайдера
- **THEN** его модели регистрируются в JSON-реестре, loop работает с ними без правок

### Requirement: NVIDIA NIM Chat Completions adapter

The NVIDIA adapter SHALL use NVIDIA's `/v1/chat/completions` streaming endpoint and SHALL keep its wire format inside the adapter. It SHALL translate streamed text, reasoning, tool calls, and usage into project types.

#### Scenario: Stream text and reasoning

- **WHEN** NVIDIA streams `content` and `reasoning_content` deltas
- **THEN** the adapter emits text and thinking events as each delta arrives

#### Scenario: Assemble streamed tool calls

- **WHEN** NVIDIA sends tool-call IDs, names, and JSON arguments across indexed deltas
- **THEN** the adapter combines each index into an assistant tool-call part with its original ID and complete arguments

#### Scenario: Translate streamed usage

- **WHEN** the stream includes prompt, completion, reasoning, and cached-token usage
- **THEN** the response maps those values into the project's usage record and preserves the provider request ID

#### Scenario: Disable tools on a final turn

- **WHEN** the request is marked final
- **THEN** the adapter sends no tool definitions and sets `tool_choice` to `none`

#### Scenario: Map reasoning levels by model

- **WHEN** a supported thinking level is requested for Lightning 30B or Super VL 120B
- **THEN** the adapter sends the documented `reasoning_budget` or `reasoning_effort` value for that model family
