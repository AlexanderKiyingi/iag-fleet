package store

import (
	"context"
	"errors"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/iag/fleet-tool/backend/internal/models"
)

// NotificationsStore owns reads + writes against the notifications and
// notification_preferences tables. Mounted on Repository.Notifications.
type NotificationsStore struct {
	pool *pgxpool.Pool
}

// NotificationInput is what the producer passes to Upsert.
type NotificationInput struct {
	UserID   string
	Kind     string
	RefType  string
	RefID    string
	Severity string
	Title    string
	Body     string
	Href     string
}

// Upsert inserts a notification if (user_id, kind, ref_type, ref_id) is new.
func (s *NotificationsStore) Upsert(ctx context.Context, in NotificationInput) (created bool, id string, err error) {
	id = newNotificationID()
	const q = `
        INSERT INTO notifications
            (id, user_id, kind, ref_type, ref_id, severity, title, body, href)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
        ON CONFLICT (user_id, kind, ref_type, ref_id) DO NOTHING
        RETURNING id`
	var returned string
	err = s.pool.QueryRow(ctx, q,
		id, in.UserID, in.Kind, in.RefType, in.RefID,
		in.Severity, in.Title, in.Body, in.Href,
	).Scan(&returned)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return true, returned, nil
}

func (s *NotificationsStore) List(ctx context.Context, userID string, limit int) ([]models.Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	const q = `
        SELECT id, user_id, kind, ref_type, ref_id, severity, title, body, href,
               to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
               COALESCE(to_char(seen_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
               COALESCE(to_char(dismissed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')
        FROM notifications
        WHERE user_id = $1 AND dismissed_at IS NULL
        ORDER BY created_at DESC
        LIMIT $2`
	rows, err := s.pool.Query(ctx, q, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.Notification, 0, limit)
	for rows.Next() {
		var n models.Notification
		if err := rows.Scan(
			&n.ID, &n.UserID, &n.Kind, &n.RefType, &n.RefID, &n.Severity,
			&n.Title, &n.Body, &n.Href, &n.CreatedAt, &n.SeenAt, &n.DismissedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *NotificationsStore) UnreadCount(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM notifications
         WHERE user_id = $1 AND seen_at IS NULL AND dismissed_at IS NULL`,
		userID,
	).Scan(&n)
	return n, err
}

func (s *NotificationsStore) MarkSeen(ctx context.Context, userID, id string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE notifications SET seen_at = NOW()
         WHERE id = $1 AND user_id = $2 AND seen_at IS NULL`,
		id, userID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *NotificationsStore) DismissAll(ctx context.Context, userID string) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE notifications SET dismissed_at = NOW()
         WHERE user_id = $1 AND dismissed_at IS NULL`,
		userID,
	)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (s *NotificationsStore) Preferences(ctx context.Context, userID string) (models.NotificationPreferences, error) {
	var muted []string
	err := s.pool.QueryRow(ctx,
		`SELECT muted_kinds FROM notification_preferences WHERE user_id = $1`,
		userID,
	).Scan(&muted)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.NotificationPreferences{UserID: userID, MutedKinds: []string{}}, nil
	}
	if err != nil {
		return models.NotificationPreferences{}, err
	}
	if muted == nil {
		muted = []string{}
	}
	return models.NotificationPreferences{UserID: userID, MutedKinds: muted}, nil
}

func (s *NotificationsStore) PutPreferences(ctx context.Context, userID string, kinds []string) error {
	if kinds == nil {
		kinds = []string{}
	}
	_, err := s.pool.Exec(ctx, `
        INSERT INTO notification_preferences (user_id, muted_kinds, updated_at)
        VALUES ($1, $2, NOW())
        ON CONFLICT (user_id) DO UPDATE
            SET muted_kinds = EXCLUDED.muted_kinds,
                updated_at  = NOW()`,
		userID, kinds,
	)
	return err
}

// RecipientEmail returns the email for a registered platform user, if any.
func (s *NotificationsStore) RecipientEmail(ctx context.Context, userID string) (string, error) {
	var email string
	err := s.pool.QueryRow(ctx,
		`SELECT email FROM notification_recipients WHERE user_id = $1`, userID,
	).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// RememberSender keeps the address on the sign-in that sent a request.
func (s *NotificationsStore) RememberSender(ctx context.Context, requestType, requestID, email string) error {
	_, err := s.pool.Exec(ctx, `
        INSERT INTO request_senders (request_type, request_id, email) VALUES ($1, $2, $3)
        ON CONFLICT DO NOTHING`, requestType, requestID, email)
	return err
}

// SenderEmail is where to write to whoever sent a request; "" when unknown.
func (s *NotificationsStore) SenderEmail(ctx context.Context, requestType, requestID string) (string, error) {
	var email string
	err := s.pool.QueryRow(ctx,
		`SELECT email FROM request_senders WHERE request_type = $1 AND request_id = $2`, requestType, requestID,
	).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// EmailLists returns who is emailed about requests, by list.
func (s *NotificationsStore) EmailLists(ctx context.Context) (map[string][]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT list, emails FROM request_email_lists`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var list string
		var emails []string
		if err := rows.Scan(&list, &emails); err != nil {
			return nil, err
		}
		out[list] = emails
	}
	return out, rows.Err()
}

// PutEmailLists replaces the lists given, all or none.
func (s *NotificationsStore) PutEmailLists(ctx context.Context, lists map[string][]string, user string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for list, emails := range lists {
			if _, err := tx.Exec(ctx, `
                INSERT INTO request_email_lists (list, emails, updated_by) VALUES ($1, $2, $3)
                ON CONFLICT (list) DO UPDATE
                    SET emails = EXCLUDED.emails, updated_by = EXCLUDED.updated_by, updated_at = NOW()`,
				list, emails, user); err != nil {
				return err
			}
		}
		return nil
	})
}

// RegisterRecipient records a platform user for in-app notification fan-out.
func (s *NotificationsStore) RegisterRecipient(ctx context.Context, userID, email string) error {
	_, err := s.pool.Exec(ctx, `
        INSERT INTO notification_recipients (user_id, email, registered_at)
        VALUES ($1, $2, NOW())
        ON CONFLICT (user_id) DO UPDATE
            SET email = CASE WHEN EXCLUDED.email <> '' THEN EXCLUDED.email ELSE notification_recipients.email END`,
		userID, email,
	)
	return err
}

// ActiveRecipientIDs lists platform users registered via GET /api/users/me.
func (s *NotificationsStore) ActiveRecipientIDs(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT user_id FROM notification_recipients ORDER BY registered_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0, 16)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *NotificationsStore) MutedKindsByUser(ctx context.Context) (map[string]map[string]struct{}, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT user_id, muted_kinds FROM notification_preferences`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]struct{}, 16)
	for rows.Next() {
		var uid string
		var kinds []string
		if err := rows.Scan(&uid, &kinds); err != nil {
			return nil, err
		}
		set := make(map[string]struct{}, len(kinds))
		for _, k := range kinds {
			set[k] = struct{}{}
		}
		out[uid] = set
	}
	return out, rows.Err()
}

// LegacyMutedKindsByUser supports int64 keys during transition (unused after 0005).
func LegacyUserIDString(id int64) string {
	return strconv.FormatInt(id, 10)
}

// newNotificationID mints the primary key for a notification row.
//
// It used to return "NTF-<16 hex chars>". Migration 0043 retyped
// notifications.id to uuid, and this generator was not changed with it, so
// every insert failed on its own primary key:
//
//	ERROR: invalid input syntax for type uuid: "NTF-08b711aa254b7597" (22P02)
//
// Upsert logs that at WARN and carries on, so nothing crashed and nothing
// paged — in-app notifications simply stopped being delivered, for every user
// and every kind, from the moment 0043 landed.
//
// The column also carries DEFAULT gen_random_uuid() from 0043, but the insert
// binds id explicitly so the default never applies. Minting here keeps the id
// available to the caller without a round trip.
func newNotificationID() string {
	return uuid.NewString()
}
