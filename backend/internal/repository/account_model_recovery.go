package repository

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Only an active, schedulable account can acquire a new recovery marker.
// A late upstream failure must never claim a manual pause.
const setAccountErrorSQL = `
UPDATE accounts SET status = 'error', error_message = $2, schedulable = FALSE,
    auto_resume_model = CASE
        WHEN schedulable AND status = 'active' AND type = 'apikey' AND platform IN ('openai','anthropic') THEN NULLIF($3::text, '')
        WHEN NOT schedulable THEN auto_resume_model
    END, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL AND status IN ('active','error')
  AND (schedulable OR auto_resume_model IS NOT NULL)`

const setAccountSchedulingSQL = `
UPDATE accounts SET schedulable = $2, auto_resume_model = NULL, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL`

// A model-specific plan controls its own cadence. Respect opt-outs.
const pendingAccountModelTestsSQL = `
SELECT a.id, a.auto_resume_model, a.updated_at FROM accounts a
WHERE a.auto_resume_model IS NOT NULL AND NOT a.schedulable
  AND a.deleted_at IS NULL AND a.status IN ('active','error')
  AND (a.expires_at IS NULL OR a.expires_at > NOW())
  AND NOT EXISTS (SELECT 1 FROM scheduled_test_plans p WHERE p.account_id=a.id AND p.model_id=a.auto_resume_model)
  AND (NOT EXISTS (SELECT 1 FROM scheduled_test_plans p WHERE p.account_id=a.id)
       OR EXISTS (SELECT 1 FROM scheduled_test_plans p WHERE p.account_id=a.id AND p.enabled AND p.auto_recover))
ORDER BY a.id`

func (r *accountRepository) PendingAccountModelTests(ctx context.Context) ([]service.PendingAccountModelTest, error) {
	rows, err := r.sql.QueryContext(ctx, pendingAccountModelTestsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []service.PendingAccountModelTest
	for rows.Next() {
		var t service.PendingAccountModelTest
		if err := rows.Scan(&t.AccountID, &t.Model, &t.Revision); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const resumeTestedAccountSQL = `
UPDATE accounts SET status='active', error_message='', schedulable=TRUE, auto_resume_model=NULL, updated_at=NOW()
WHERE id=$1 AND auto_resume_model=$2 AND updated_at=$3 AND NOT schedulable
 AND deleted_at IS NULL AND status IN ('error','active')
 AND (expires_at IS NULL OR expires_at>NOW())
 AND (rate_limit_reset_at IS NULL OR rate_limit_reset_at<=NOW())
 AND (overload_until IS NULL OR overload_until<=NOW())
 AND (temp_unschedulable_until IS NULL OR temp_unschedulable_until<=NOW())`

func (r *accountRepository) ResumeTestedAccount(ctx context.Context, id int64, model string, revision time.Time) (bool, error) {
	result, err := r.sql.ExecContext(ctx, resumeTestedAccountSQL, id, model, revision)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
		logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue model recovery failed: account=%d err=%v", id, err)
	}
	r.syncSchedulerAccountSnapshot(ctx, id)
	return true, nil
}
