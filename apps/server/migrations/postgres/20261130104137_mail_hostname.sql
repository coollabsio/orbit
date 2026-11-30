-- Postgres
-- The mail server's host name from Admin → Mail. ORBIT_MAIL_HOSTNAME wins over it.
ALTER TABLE instance_settings ADD COLUMN mail_hostname TEXT;
