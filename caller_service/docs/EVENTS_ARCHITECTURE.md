# Контракт бота и голосового сервиса

HTTP POST /parse и подключение к WebSocket /ws требуют `Authorization: Bearer <CALLER_AUTH_TOKEN>`. Сервер принимает подключения без браузерного Origin. Прямого HTTP-запуска звонка нет.

## Предпросмотр

POST /parse принимает JSON с полем `text`. Ответ содержит строки `phone_number`, `organization`, `context`, `display_name`, `address` и флаг `is_hotline`. Явный номер в тексте имеет приоритет. Если его нет, используется поиск организации. Перед подтверждением покажите пользователю найденный номер, филиал и цель. Адрес может отсутствовать и служит подсказкой. Ответ 429 означает исчерпание лимита или недоступность учёта запросов. Повторный разбор может снова списать квоту.

## Одна заявка на WebSocket

После `ws.connected` у клиента есть 10 секунд на запуск. Один идентификатор заявки обозначает одно подтверждение и сохраняется при повторной передаче. Формат `[a-zA-Z0-9_-]{8,80}`, например ULID. Ниже приведён пример формата для внутренней линии.

```json
{"action":"start_call","request_id":"example-confirmation-01","phone_number":"70000000000","text":"Уточни часы работы.","interactive":true}
```

Каждое событие содержит `type`, `timestamp` в UTC, после запуска — `call_id`, а при наличии данных — объект `payload`. Событие `call.started` подтверждает резерв заявки. Организация могла ещё не ответить. Преждевременное закрытие WS отменяет вызов. При потере соединения не повторяйте запуск с новым идентификатором автоматически.

| Событие | Данные или смысл |
|---|---|
| ws.connected | Готовность принять одну заявку |
| call.started | phone_number |
| call.connecting, yandex.connecting, yandex.connected, yandex.session_ready | Подготовка голосовой модели |
| asterisk.originate_sent | Отправка запроса на набор |
| asterisk.audiosocket_ready | Абонент ответил и установлено аудиосоединение |
| yandex.speech_started, yandex.speech_stopped | Границы речи абонента |
| yandex.input_transcript | text, распознанная реплика абонента |
| yandex.text_delta, yandex.response_done | Поле text и конец ответа агента. В интерактивном режиме сервис ждёт полный результат модели, чтобы не озвучить вопрос, предназначенный клиенту. В обычном режиме после проверки законченного текста остальные фрагменты звука идут потоком |
| clarification.request | clarification_id и question, ожидание клиента до 30 секунд |
| clarification.resolved, clarification.timeout | clarification_id, исход уточнения |
| asterisk.hangup | Закрытие телефонного сеанса |
| call.ended | reason из farewell, abonent_hangup, no_answer, audiosocket_timeout, timeout, cancelled, role_guard, voice_error, conversation_timeout. До ответа для no_answer и audiosocket_timeout передаётся dial_status и при наличии числовой hangup_cause |
| call.error | message и source. При отказе до принятия заявки нет call_id |

Значение `dial_status` ограничено `progress`, `ringing`, `busy`, `rejected`, `unavailable` и `unknown`. По [контракту DialState](https://docs.asterisk.org/Asterisk_20_Documentation/API_Documentation/AMI_Events/DialState/) PROGRESS и RINGING — разные события. Значение `progress` само по себе не доказывает, что телефон звонил. Нулевой код завершения не доказывает отказ. На набор внешнего номера отводится до 45 с, служебного до 25 с в пределах общего лимита.

Ответ на вопрос передают **по этому же соединению**. Запоздалый ответ с прежним идентификатором не применяется к другому вопросу. Для отмены передают `cancel_call`.

Ответ клиента озвучивается через [SpeechKit LiveTTS](https://aistudio.yandex.ru/ru/docs/speechkit/tts/api/tts-v3-rest) голосом Ирины. Используется тот же ключ с правом синтеза. Результат инструмента и переданная реплика добавляются в историю [Realtime](https://aistudio.yandex.ru/ru/docs/ai-studio/realtime/) без генерации продолжения. До начала следующей реплики по телефону дополнительные ответы модели отбрасываются. После 30 секунд ожидания помощник сообщает, что клиент пока не ответил. Ошибка синтеза не вызывает повторного набора.

```json
{"action":"clarification.response","call_id":"<call_id>","clarification_id":"<clarification_id>","response":"Завтра"}
```

```json
{"action":"cancel_call","call_id":"<call_id>"}
```

Поток завершается одним из событий `call.ended` и `call.error`. Обрыв без события означает неопределённый результат. Для брони бизнес-результат определяет бот по транскрипту. Событие прощания не доказывает согласие абонента.
