set -eu

for attempt in $(seq 1 30); do
    ready=$(psql -XAt -v ON_ERROR_STOP=1 -c "SELECT to_regclass('public.\"LiteLLM_SpendLogs\"') IS NOT NULL")
    if [ "$ready" = t ]; then
        exec psql -X -v ON_ERROR_STOP=1 -f /setup/spend-reader.sql
    fi
    sleep 2
done

echo 'LiteLLM_SpendLogs is missing. Start LiteLLM before Grafana.' >&2
exit 1
