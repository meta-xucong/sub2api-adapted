package veyra

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type provider404tokenWalletFixture struct {
	BalanceAccountService
	claims int
}

func (w *provider404tokenWalletFixture) CreditProvider404tokenRewards(_ context.Context, _ int64, _ []string) (service.Provider404tokenCredit, error) {
	w.claims++
	return service.Provider404tokenCredit{AddedImages: 1, Amount: "0.02"}, nil
}

func (w *provider404tokenWalletFixture) Provider404tokenRewardHistory(context.Context, int64, int64) (service.Provider404tokenHistory, error) {
	return service.Provider404tokenHistory{Amount: "0.00", History: []service.Provider404tokenHistoryItem{}}, nil
}

func Test404tokenWalletUsesSeparateTokenAndRejectsCallerAmounts(t *testing.T) {
	router := gin.New()
	wallet := &provider404tokenWalletFixture{}
	secret, oldSecret := strings.Repeat("a", 32), strings.Repeat("b", 32)
	registerProvider404tokenRewards(router.Group("/api/veyra"), RoutesConfig{
		Provider404tokenToken: secret, InternalToken: oldSecret,
	}, wallet)
	const path = "/api/veyra/internal/provider-404token/rewards/42"
	const batch = `{"receipt_ids":["receipt_102030405060708090a0b0c0d0e0ffff"]}`

	request := func(token, payload string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		r.Header.Set("X-Veyra-404token-Reward-Token", token)
		router.ServeHTTP(recorder, r)
		return recorder
	}

	require.Equal(t, http.StatusForbidden, request(oldSecret, batch).Code)
	require.Equal(t, http.StatusBadRequest, request(secret, `{"receipt_ids":[],"amount":"100.00"}`).Code)
	require.Zero(t, wallet.claims)
	result := request(secret, batch)
	require.Equal(t, http.StatusOK, result.Code)
	require.Contains(t, result.Body.String(), `"amount":"0.02"`)
	require.Equal(t, 1, wallet.claims)
}
