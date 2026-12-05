package identity

import (
	"context"
	"database/sql"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// TakeEmailQuotaWait is TakeEmailQuota that also says how long to wait when a quota refuses (D2: the invitation
// email limit's Retry-After). Zero: the email was counted.
func TakeEmailQuotaWait(ctx context.Context, database *db.Database, quotas []EmailQuota, now timestamp.Millis) (time.Duration, error) {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	wait := int64(0)
	for _, q := range quotas {
		var sent int64
		var first, last sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) AS sent, MIN(sent_at) AS first_at, MAX(sent_at) AS last_at "+
			"FROM email_sends WHERE scope = $1 AND subject = $2 AND sent_at > $3", q.Scope, q.Subject,
			now.Int64()-dayMillis).Scan(&sent, &first, &last); err != nil {
			return 0, err
		}
		if sent == 0 {
			continue
		}
		wait = max(wait, last.Int64+q.Cooldown.Milliseconds()-now.Int64())
		if sent >= int64(q.PerDay) {
			wait = max(wait, first.Int64+dayMillis-now.Int64())
		}
	}
	if wait > 0 {
		return time.Duration(wait) * time.Millisecond, nil
	}
	for _, q := range quotas {
		if _, err := tx.ExecContext(ctx, "INSERT INTO email_sends (scope, subject, sent_at) VALUES ($1, $2, $3)",
			q.Scope, q.Subject, now); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM email_sends WHERE sent_at <= $1", now.Int64()-dayMillis); err != nil {
		return 0, err
	}
	return 0, tx.Commit()
}
