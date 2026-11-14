# Spec Delta

## MODIFIED Requirements

### Requirement: Per-provider request serialization

The router SHALL support a provider configuration flag `serialize_requests`. When enabled, at most one LLM streaming attempt may be active for that provider within a single router instance, across its models and sessions. Additional calls SHALL NOT wait for the slot: they SHALL immediately proceed to the next available target of the session's chain, and the busy skip SHALL NOT be recorded as a provider error. The slot SHALL be released when the provider attempt ends, including on errors.

#### Scenario: Concurrent users share a serialized provider

- **WHEN** two sessions call the same provider while `serialize_requests` is enabled
- **THEN** only one attempt runs at a time; the second call does not wait and proceeds to the next available target of its chain

#### Scenario: Queued request is cancelled

- **WHEN** a caller context is cancelled while the router is switching targets after a busy skip
- **THEN** the router returns the cancellation without sending a provider request

#### Scenario: First request places provider in cooldown

- **WHEN** a call finds the provider in cooldown set by a previous attempt
- **THEN** the call skips the provider without sending another request

#### Scenario: Serialization is disabled

- **WHEN** `serialize_requests` is omitted or false
- **THEN** the router preserves the provider's existing concurrent behavior

#### Scenario: Busy skip is not an error

- **WHEN** a call skips a provider because its slot is busy
- **THEN** no cooldown is set, no error attempt is recorded for that provider, and the session continues on the next target

### Requirement: Распознавание ошибок и локдауны провайдеров
SHALL Ответ провайдера классифицируется по паттернам из его конфига — подстроки и регулярки по телу ответа (JSON, короткая фраза), статусу и gRPC-ошибкам, включая 429-подобные лимиты. Паттерны и времена ожидания задаются в JSON-конфиге провайдера без правок кода. Класс «лимит/недоступность» переводит локдаун на объявленное время; охват локдауна задаётся флагом провайдера в конфиге — весь провайдер или только упавшая модель, при охвате «модель» соседние модели этого же провайдера остаются в цепочке. Состояние (кто и когда падал) хранится в памяти процесса.

#### Scenario: 429 от провайдера
- **WHEN** провайдер вернул 429, а в его конфиге паттерн лимита помечен ожиданием «до завтра»
- **THEN** ошибка распознана, локдаун (в охвате, заданном флагом провайдера) действует до завтра, последующие вызовы обходят заблокированные цели

#### Scenario: Новый паттерн ошибки в конфиге
- **WHEN** в конфиг провайдера добавлен паттерн ранее неизвестной ошибки
- **THEN** классификация работает с этим паттерном, код не изменялся

#### Scenario: Охват «модель» сохраняет соседнюю модель в цепочке
- **WHEN** у провайдера с флагом охвата «модель» модель A попала в локдаун по паттерну лимита
- **THEN** модель A пропускается во всех цепочках, а модель B того же провайдера остаётся доступной и сессия продолжается на ней

#### Scenario: Охват «провайдер» блокирует все модели
- **WHEN** у провайдера с флагом охвата «провайдер» сработал паттерн серьёзной ошибки
- **THEN** в локдаун уходят все модели этого провайдера, следующая цель цепочки — другой провайдер

## ADDED Requirements

### Requirement: Rate limit без очереди
SHALL Гейт rate limit провайдера не ставит вызов в очередь: когда лимит исчерпан (включая очередь пула `serialize_requests`), вызов мгновенно переходит к следующей доступной цели цепочки, а сам вызов не считается ошибкой провайдера. Пропуск фиксируется в учёте как пропуск по лимиту, без локдауна — локдаун ставит только классифицированная ошибка из конфига.

#### Scenario: Лимит исчерпан — вызов уходит дальше
- **WHEN** вызов у провайдера получает отказ гейта rate limit
- **THEN** вызов немедленно пробует следующую доступную цель цепочки и не ждёт следующего окна лимита

#### Scenario: Пропуск по лимиту не лочит провайдера
- **WHEN** вызов был пропущен гейтом rate limit
- **THEN** локдаун не устанавливается, остальные цели того же провайдера остаются в цепочке

### Requirement: Прилипание плана сессии к последней успешной цели
SHALL План вызова сессии пересортировывается: последняя успешно обслужившая сессию цель (провайдер×модель) идёт первой, остальные цели сохраняют исходный порядок цепочки. Прилипание — сортировка, а не запрет: цель в локдауне или исчерпавшая попытки проваливается вниз обычным порядком, успех на новой цели перезаписывает прилипание, возврат к предыдущей цели при её здоровье не происходит. Состояние прилипания живёт в памяти процесса и не переживает рестарт.

#### Scenario: Сессия продолжается с обслужившей её цели
- **WHEN** цель X успешно обслужила турн сессии и не находится в локдауне
- **THEN** следующий турн той же сессии начинается с цели X

#### Scenario: Отказ цели не создаёт дедлока
- **WHEN** прилипшая цель X получила ошибку и исчерпала попытки, а турн завершился успешно на цели Y
- **THEN** следующий турн начинается с цели Y, а цель X возвращается в цепочку на своё исходное место

#### Scenario: Чужие сессии не зависят от прилипания
- **WHEN** сессия S прилипла к цели X
- **THEN** планы остальных сессий строятся по их собственному прилипанию и исходному порядку цепочки
