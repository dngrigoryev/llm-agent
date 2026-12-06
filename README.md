# Персональный AI-ассистент

Агент на Go с собственным циклом вызова инструментов и моделями Ollama через LiteLLM. CLI и Telegram используют общие историю, долгосрочную память и очередь задач в SQLite. Агент умеет читать и редактировать файлы проекта, подключать MCP-инструменты и запускать Bash и PowerShell.

## Быстрый старт (Linux / WSL)

Нужны **Go 1.25+**, запущенный **Ollama** и **Docker**. Выполнять команды нужно из корня проекта.

### 1. Загрузить модели и запусти шлюз

```bash
ollama pull qwen3.5:2b
ollama pull qwen3.5:4b
ollama pull qwen3-embedding:0.6b

read -rsp 'LiteLLM master key: ' LITELLM_MASTER_KEY
read -rsp 'PostgreSQL password: ' LITELLM_DB_PASSWORD
export LITELLM_MASTER_KEY LITELLM_DB_PASSWORD
docker compose -p lab1-litellm -f compose.litellm.yaml up -d
```

### 2. Создать виртуальный ключ и запусти CLI

Если рабочего виртуального ключа ещё нет, создайте его:

```bash
curl -fsS http://127.0.0.1:4001/key/generate \
  -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"key_alias":"lab1-agent","key_type":"llm_api"}'
```

Вставь значение поля `key` в приглашение ниже:

```bash
read -rsp 'LiteLLM virtual key: ' LITELLM_API_KEY
export LITELLM_API_KEY
go run ./cmd/agent
```