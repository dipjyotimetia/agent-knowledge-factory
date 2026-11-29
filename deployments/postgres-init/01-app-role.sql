-- Local Compose only. The password is a development default, not a production
-- secret. Production injects AKF_DATABASE_URL from a secret manager and does
-- not mount this file.
DO $$
BEGIN
    CREATE ROLE akf_app LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
EXCEPTION
    WHEN duplicate_object THEN NULL;
END $$;

GRANT CONNECT ON DATABASE akf TO akf_app;
GRANT USAGE ON SCHEMA public TO akf_app;

-- Publication control. A member of akf_app that may also lift holds and write
-- quarantines. Local Compose only: production creates this role in its own
-- secret manager flow.
DO $$
BEGIN
    CREATE ROLE akf_operator LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
EXCEPTION
    WHEN duplicate_object THEN NULL;
END $$;

GRANT CONNECT ON DATABASE akf TO akf_operator;
GRANT USAGE ON SCHEMA public TO akf_operator;
