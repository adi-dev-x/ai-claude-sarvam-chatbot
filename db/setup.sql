-- Sets up the ai-chatbot database: creates it if it is missing, then the appointments table
-- (the calls the central agent books). Safe to run again.
--
--   psql -U postgres -d postgres -f db/setup.sql
--
-- Then in .env:
--   DATABASE_URL=postgres://postgres@localhost:5432/aichatbot?sslmode=disable
--
-- The server also applies the table on start, so this is only needed once per database,
-- or where the server's role may not create tables.

SELECT 'CREATE DATABASE aichatbot'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'aichatbot')\gexec

\connect aichatbot

\ir ../internal/schedule/schema.sql

\echo 'aichatbot is ready: set DATABASE_URL=postgres://postgres@localhost:5432/aichatbot?sslmode=disable'
