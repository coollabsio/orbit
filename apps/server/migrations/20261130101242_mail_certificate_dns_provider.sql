-- SQLite
-- A DNS provider API that publishes the DNS-01 TXT record by itself: the provider, the zone (its ID at the
-- provider and its name for the admin page), the API token sealed with the app key, and the TXT record Orbit
-- created for the running order, so a later run can delete it after a crash.
ALTER TABLE mail_certificate ADD COLUMN dns_provider TEXT CHECK (dns_provider IS NULL OR dns_provider IN ('cloudflare'));
ALTER TABLE mail_certificate ADD COLUMN dns_zone_id TEXT;
ALTER TABLE mail_certificate ADD COLUMN dns_zone_name TEXT;
ALTER TABLE mail_certificate ADD COLUMN dns_token_sealed BLOB;
ALTER TABLE mail_certificate ADD COLUMN dns_record_id TEXT;
