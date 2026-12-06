//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestProvider404tokenRewardPostgresPreservesHistoryAndCreditsReplayOnce(t *testing.T) {
	ctx, repo, userID := newVeyraDebitIntegrationFixture(t, 10.02)
	historicalReceipt := fmt.Sprintf("receipt_%016x%016x", userID, 1)
	newReceipt := fmt.Sprintf("receipt_%016x%016x", userID, 2)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(),
			"DELETE FROM veyra_404token_reward_batches WHERE user_id = $1", userID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(),
			"DELETE FROM veyra_404token_reward_receipts WHERE user_id = $1", userID)
		require.NoError(t, err)
	})

	// Represent a receipt and balance already applied by the released wallet.
	_, err := integrationDB.ExecContext(ctx, `
		INSERT INTO veyra_404token_reward_receipts (receipt_id,user_id,credited_at)
		VALUES ($1,$2,'2025-01-01T00:00:00Z')`, historicalReceipt, userID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `
		INSERT INTO veyra_404token_reward_batches (user_id,images,balance_after,credited_at)
		VALUES ($1,1,10.02,'2025-01-01T00:00:00Z')`, userID)
	require.NoError(t, err)

	accounts := service.NewUserService(repo, nil, nil, nil)
	before, err := accounts.Provider404tokenRewardHistory(ctx, userID, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), before.Images)
	require.Len(t, before.History, 1)
	require.Equal(t, "10.02000000", before.History[0].BalanceAfter)
	requireVeyraDebitBalance(t, ctx, userID, "10.02000000")

	type outcome struct {
		credit service.Provider404tokenCredit
		err    error
	}
	start := make(chan struct{})
	outcomes := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			credit, err := accounts.CreditProvider404tokenRewards(ctx, userID, []string{newReceipt, historicalReceipt})
			outcomes <- outcome{credit, err}
		}()
	}
	close(start)
	credits := make([]service.Provider404tokenCredit, 0, 2)
	for range 2 {
		got := <-outcomes
		require.NoError(t, got.err)
		credits = append(credits, got.credit)
	}
	require.ElementsMatch(t, []service.Provider404tokenCredit{
		{AddedImages: 1, Amount: "0.02"}, {AddedImages: 0, Amount: "0.00"},
	}, credits)
	requireVeyraDebitBalance(t, ctx, userID, "10.04000000")

	after, err := accounts.Provider404tokenRewardHistory(ctx, userID, 0)
	require.NoError(t, err)
	require.Equal(t, int64(2), after.Images)
	require.Equal(t, "0.04", after.Amount)
	require.Len(t, after.History, 2)
	require.Equal(t, "10.04000000", after.History[0].BalanceAfter)
	require.Equal(t, before.History[0], after.History[1])
}
