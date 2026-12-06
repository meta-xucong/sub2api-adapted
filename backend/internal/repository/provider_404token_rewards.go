package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *userRepository) CreditProvider404tokenRewards(ctx context.Context, userID int64, receipts []string) (int, error) {
	db, ok := r.sql.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	if !ok {
		return 0, service.ErrProviderRewardStore
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM users WHERE id=$1 AND deleted_at IS NULL FOR UPDATE", userID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, service.ErrProviderRewardInactive
	}
	if err != nil {
		return 0, err
	}
	if status != service.StatusActive {
		return 0, service.ErrProviderRewardInactive
	}

	added := 0
	for _, receipt := range receipts {
		var owner int64
		err = tx.QueryRowContext(ctx, `
			INSERT INTO veyra_404token_reward_receipts (receipt_id,user_id) VALUES ($1,$2)
			ON CONFLICT (receipt_id) DO NOTHING RETURNING user_id`, receipt, userID).Scan(&owner)
		if err == nil {
			added++
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err = tx.QueryRowContext(ctx, "SELECT user_id FROM veyra_404token_reward_receipts WHERE receipt_id=$1", receipt).Scan(&owner); err != nil {
			return 0, err
		}
		if owner != userID {
			return 0, service.ErrProviderRewardConflict
		}
	}
	if added > 0 {
		_, err = tx.ExecContext(ctx, `
			WITH credited AS (
				UPDATE users SET balance=balance+$2::numeric, updated_at=NOW()
				WHERE id=$1 RETURNING balance
			)
			INSERT INTO veyra_404token_reward_batches (user_id,images,balance_after)
			SELECT $1,$3,balance FROM credited`, userID, service.Provider404tokenRewardAmount(int64(added)), added)
		if err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return added, nil
}

func (r *userRepository) Provider404tokenRewardHistory(ctx context.Context, userID, before int64) (service.Provider404tokenHistory, error) {
	// A single statement gives the totals and page the same database snapshot.
	rows, err := r.sql.QueryContext(ctx, `
		WITH totals AS (
			SELECT COALESCE(SUM(images),0) AS images FROM veyra_404token_reward_batches WHERE user_id=$1
		), page AS (
			SELECT id,images,balance_after,credited_at FROM veyra_404token_reward_batches
			WHERE user_id=$1 AND ($2::bigint=0 OR id<$2) ORDER BY id DESC LIMIT 21
		)
		SELECT totals.images, page.id, page.images, page.balance_after::text, page.credited_at
		FROM totals LEFT JOIN page ON TRUE ORDER BY page.id DESC`, userID, before)
	if err != nil {
		return service.Provider404tokenHistory{}, err
	}
	defer func() { _ = rows.Close() }()
	value := service.Provider404tokenHistory{History: []service.Provider404tokenHistoryItem{}}
	var lastID int64
	for rows.Next() {
		var id, images sql.NullInt64
		var balance sql.NullString
		var created sql.NullTime
		if err := rows.Scan(&value.Images, &id, &images, &balance, &created); err != nil {
			return service.Provider404tokenHistory{}, err
		}
		if !id.Valid {
			continue
		}
		if len(value.History) == 20 {
			value.NextBefore = &lastID
			break
		}
		lastID = id.Int64
		value.History = append(value.History, service.Provider404tokenHistoryItem{
			Images: int(images.Int64), Amount: service.Provider404tokenRewardAmount(images.Int64),
			BalanceAfter: balance.String, CreditedAt: created.Time.In(time.UTC),
		})
	}
	if err := rows.Err(); err != nil {
		return service.Provider404tokenHistory{}, err
	}
	value.Amount = service.Provider404tokenRewardAmount(value.Images)
	return value, nil
}
