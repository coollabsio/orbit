-- Postgres: the same change as apps/server/migrations/20261212103508_mail_inline_attachments.sql
-- Only an allowed image with a Content-ID is inline (the body shows it through cid:); list every other part as an
-- attachment (#209), then flag the messages and threads that now have one. The flags only go from 0 to 1.
UPDATE mail_attachments SET disposition = 'attachment'
WHERE disposition = 'inline'
  AND (content_id IS NULL OR sniffed_type NOT IN ('image/png', 'image/jpeg', 'image/gif', 'image/webp', 'image/avif'));

UPDATE mail_messages SET has_attachments = 1
WHERE has_attachments = 0
  AND EXISTS (SELECT 1 FROM mail_attachments a WHERE a.message_id = mail_messages.id AND a.disposition = 'attachment');

UPDATE mail_threads SET has_attachments = 1
WHERE has_attachments = 0
  AND EXISTS (SELECT 1 FROM mail_thread_messages tm JOIN mail_messages m ON m.id = tm.message_id
              WHERE tm.thread_id = mail_threads.id AND m.has_attachments = 1);
