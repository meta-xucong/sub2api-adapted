package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

var (
	ErrProviderRewardInvalid  = errors.New("invalid 404token reward batch")
	ErrProviderRewardConflict = errors.New("404token receipt belongs to a different account")
	ErrProviderRewardInactive = errors.New("404token reward account unavailable")
	ErrProviderRewardStore    = errors.New("404token reward storage unavailable")
	receipt404tokenPattern    = regexp.MustCompile("^receipt_[0-9a-f]{32}$")
)

type Provider404tokenCredit struct {
	AddedImages int    `json:"added_images"`
	Amount      string `json:"amount"`
}

type Provider404tokenHistoryItem struct {
	Images       int       `json:"images"`
	Amount       string    `json:"amount"`
	BalanceAfter string    `json:"balance_after"`
	CreditedAt   time.Time `json:"credited_at"`
}

type Provider404tokenHistory struct {
	Images     int64                         `json:"images"`
	Amount     string                        `json:"amount"`
	History    []Provider404tokenHistoryItem `json:"history"`
	NextBefore *int64                        `json:"next_before"`
}

type provider404tokenRewardRepository interface {
	CreditProvider404tokenRewards(context.Context, int64, []string) (int, error)
	Provider404tokenRewardHistory(context.Context, int64, int64) (Provider404tokenHistory, error)
}

func Provider404tokenRewardAmount(images int64) string {
	const centsPerImage = 2
	cents := images * centsPerImage
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

func (s *UserService) CreditProvider404tokenRewards(ctx context.Context, userID int64, receipts []string) (Provider404tokenCredit, error) {
	if userID <= 0 || len(receipts) < 1 || len(receipts) > 100 {
		return Provider404tokenCredit{}, ErrProviderRewardInvalid
	}
	ids := slices.Clone(receipts)
	slices.Sort(ids)
	for i, id := range ids {
		if !receipt404tokenPattern.MatchString(id) || (i > 0 && id == ids[i-1]) {
			return Provider404tokenCredit{}, ErrProviderRewardInvalid
		}
	}
	repo, ok := s.userRepo.(provider404tokenRewardRepository)
	if !ok {
		return Provider404tokenCredit{}, ErrProviderRewardStore
	}
	added, err := repo.CreditProvider404tokenRewards(ctx, userID, ids)
	if err != nil {
		return Provider404tokenCredit{}, err
	}
	// Refresh caches even on replay, in case the first successful commit lost its response.
	if s.authCacheInvalidator != nil {
		s.authCacheInvalidator.InvalidateAuthCacheByUserID(ctx, userID)
	}
	if s.billingCache != nil {
		cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = s.billingCache.InvalidateUserBalance(cacheCtx, userID)
	}
	return Provider404tokenCredit{AddedImages: added, Amount: Provider404tokenRewardAmount(int64(added))}, nil
}

func (s *UserService) Provider404tokenRewardHistory(ctx context.Context, userID, before int64) (Provider404tokenHistory, error) {
	repo, ok := s.userRepo.(provider404tokenRewardRepository)
	if !ok {
		return Provider404tokenHistory{}, ErrProviderRewardStore
	}
	return repo.Provider404tokenRewardHistory(ctx, userID, before)
}
