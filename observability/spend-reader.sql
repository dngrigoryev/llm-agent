\getenv spend_password GRAFANA_SPEND_PASSWORD

BEGIN;

SELECT 'CREATE ROLE lab1_spend_reader'
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'lab1_spend_reader') \gexec

SET LOCAL password_encryption = 'scram-sha-256';
ALTER ROLE lab1_spend_reader WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'spend_password';
ALTER ROLE lab1_spend_reader SET default_transaction_read_only = on;

CREATE OR REPLACE VIEW public.lab1_spend AS
SELECT
    "startTime" AT TIME ZONE 'UTC' AS started_at,
    COALESCE(NULLIF(litellm_call_id, ''), request_id) AS request_id,
    COALESCE(NULLIF(model, ''), NULLIF(model_group, ''), '(unknown)') AS model,
    model_group,
    status,
    prompt_tokens,
    completion_tokens,
    spend AS spend_usd
FROM public."LiteLLM_SpendLogs";

REVOKE ALL ON public.lab1_spend FROM PUBLIC, lab1_spend_reader;
GRANT CONNECT ON DATABASE litellm TO lab1_spend_reader;
GRANT USAGE ON SCHEMA public TO lab1_spend_reader;
GRANT SELECT ON public.lab1_spend TO lab1_spend_reader;

COMMIT;
