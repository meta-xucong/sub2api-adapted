package repository

import (
	"context"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func Test404tokenRewardCreditsOnceAndReplays(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := newUserRepositoryWithSQL(nil, db)
	owner := int64(42)
	receipt := "receipt_102030405060708090a0b0c0d0e0ffff"

	for _, replay := range []bool{false, true} {
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT status FROM users .* FOR UPDATE").
			WithArgs(owner).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(service.StatusActive))
		inserted := sqlmock.NewRows([]string{"user_id"})
		if !replay {
			inserted.AddRow(owner)
		}
		mock.ExpectQuery("INSERT INTO veyra_404token_reward_receipts .* ON CONFLICT").
			WithArgs(receipt, owner).WillReturnRows(inserted)
		want := 0
		if replay {
			mock.ExpectQuery("SELECT user_id FROM veyra_404token_reward_receipts").
				WithArgs(receipt).WillReturnRows(sqlmock.NewRows([]string{"user_id"}).AddRow(owner))
		} else {
			mock.ExpectExec("WITH credited AS .* UPDATE users .* INSERT INTO veyra_404token_reward_batches").
				WithArgs(owner, "0.02", 1).WillReturnResult(sqlmock.NewResult(0, 1))
			want = 1
		}
		mock.ExpectCommit()

		got, err := repo.CreditProvider404tokenRewards(context.Background(), owner, []string{receipt})
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func Test404tokenRewardRejectsReceiptCreditedToAnotherUser(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := newUserRepositoryWithSQL(nil, db)
	owner, other := int64(42), int64(43)
	receipt := "receipt_102030405060708090a0b0c0d0e0ffff"

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT status FROM users .* FOR UPDATE").
		WithArgs(owner).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(service.StatusActive))
	mock.ExpectQuery("INSERT INTO veyra_404token_reward_receipts .* ON CONFLICT").
		WithArgs(receipt, owner).WillReturnRows(sqlmock.NewRows([]string{"user_id"}))
	mock.ExpectQuery("SELECT user_id FROM veyra_404token_reward_receipts").
		WithArgs(receipt).WillReturnRows(sqlmock.NewRows([]string{"user_id"}).AddRow(other))
	mock.ExpectRollback()

	_, err = repo.CreditProvider404tokenRewards(context.Background(), owner, []string{receipt})
	require.ErrorIs(t, err, service.ErrProviderRewardConflict)
	require.NoError(t, mock.ExpectationsWereMet())
}
