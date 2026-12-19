package repository

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestProbeAccountErrorWritesPreserveManualShutdown(t *testing.T) {
	for _, markError := range []bool{true, false} {
		name := "successful-probe-only-clears-error"
		if markError {
			name = "failed-probe-only-marks-active-or-error"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
			repo := newAccountRepositoryWithSQL(client, db, nil)
			if markError {
				mock.ExpectExec(`UPDATE "accounts" SET .*"schedulable" = .* WHERE .*"id" = .*"status" IN \(\$[0-9]+,\s*\$[0-9]+\)`).
					WithArgs(sqlmock.AnyArg(), service.StatusError, "upstream rejected", false, int64(37), service.StatusActive, service.StatusError).
					WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				mock.ExpectExec(`UPDATE "accounts" SET .* WHERE .*"id" = .*"status" = \$[0-9]+`).
					WithArgs(sqlmock.AnyArg(), service.StatusActive, "", int64(37), service.StatusError).
					WillReturnResult(sqlmock.NewResult(0, 0))
			}
			mock.ExpectExec("INSERT INTO scheduler_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
			if markError {
				err = repo.SetError(context.Background(), 37, "upstream rejected")
			} else {
				err = repo.ClearError(context.Background(), 37)
			}
			require.NoError(t, err)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
