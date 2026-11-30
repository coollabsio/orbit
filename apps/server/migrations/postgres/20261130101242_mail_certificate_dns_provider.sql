-- Postgres: the same change as apps/server/migrations/20261130101242_mail_certificate_dns_provider.sql
ALTER TABLE mail_certificate ADD COLUMN dns_provider TEXT CHECK (dns_provider IS NULL OR dns_provider IN ('cloudflare'));
ALTER TABLE mail_certificate ADD COLUMN dns_zone_id TEXT;
ALTER TABLE mail_certificate ADD COLUMN dns_zone_name TEXT;
ALTER TABLE mail_certificate ADD COLUMN dns_token_sealed BYTEA;
ALTER TABLE mail_certificate ADD COLUMN dns_record_id TEXT;
