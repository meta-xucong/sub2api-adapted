package veyra

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type provider404tokenWallet interface {
	CreditProvider404tokenRewards(context.Context, int64, []string) (service.Provider404tokenCredit, error)
	Provider404tokenRewardHistory(context.Context, int64, int64) (service.Provider404tokenHistory, error)
}

func registerProvider404tokenRewards(group *gin.RouterGroup, cfg RoutesConfig, users BalanceAccountService) {
	wallet, ok := users.(provider404tokenWallet)
	secret := strings.TrimSpace(cfg.Provider404tokenToken)
	if !ok || len(secret) < 32 || secret == strings.TrimSpace(cfg.InternalToken) ||
		secret == strings.TrimSpace(cfg.NodeRewardCreditToken) {
		return
	}
	// Access is limited to this reward source and does not grant the Veyra internal API token.
	rewards := group.Group("/internal/provider-404token/rewards")
	rewards.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		tokens := c.Request.Header.Values("X-Veyra-404token-Reward-Token")
		if len(tokens) != 1 || subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(secret)) != 1 {
			response.Forbidden(c, "Provider reward authorization required")
			c.Abort()
			return
		}
		c.Next()
	})
	rewards.GET("/:user_id", func(c *gin.Context) {
		userID, before, valid := provider404tokenArguments(c)
		if !valid {
			return
		}
		page, err := wallet.Provider404tokenRewardHistory(c.Request.Context(), userID, before)
		if err != nil {
			writeProvider404tokenError(c, err)
			return
		}
		response.Success(c, page)
	})
	rewards.POST("/:user_id", func(c *gin.Context) {
		userID, _, valid := provider404tokenArguments(c)
		if !valid {
			return
		}
		if c.Request.URL.RawQuery != "" {
			response.BadRequest(c, "Invalid provider reward request")
			return
		}
		var input struct {
			Receipts []string `json:"receipt_ids"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			response.BadRequest(c, "Invalid provider reward request")
			return
		}
		result, err := wallet.CreditProvider404tokenRewards(c.Request.Context(), userID, input.Receipts)
		if err != nil {
			writeProvider404tokenError(c, err)
			return
		}
		response.Success(c, result)
	})
}

func provider404tokenArguments(c *gin.Context) (int64, int64, bool) {
	userID, err := strconv.ParseInt(c.Param("user_id"), 10, 64)
	before, cursorErr := strconv.ParseInt(c.DefaultQuery("before", "0"), 10, 64)
	if err != nil || userID <= 0 || cursorErr != nil || before < 0 {
		response.BadRequest(c, "Invalid provider reward request")
		return 0, 0, false
	}
	return userID, before, true
}

func writeProvider404tokenError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrProviderRewardInvalid):
		response.BadRequest(c, "Invalid provider reward request")
	case errors.Is(err, service.ErrProviderRewardConflict):
		response.Error(c, http.StatusConflict, "Provider receipt ownership conflict")
	case errors.Is(err, service.ErrProviderRewardInactive):
		response.Forbidden(c, "Provider reward account unavailable")
	default:
		response.Error(c, http.StatusServiceUnavailable, "Provider reward wallet unavailable")
	}
}
