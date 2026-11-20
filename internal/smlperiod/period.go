package smlperiod

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrPeriodClosed indicates the matching erp_account_period row has status <> 0.
	ErrPeriodClosed = errors.New("accounting period is closed")
	// ErrPeriodNotOpen indicates erp_account_period has configured rows but none open covering doc_date.
	ErrPeriodNotOpen = errors.New("no open accounting period covers document date")
)

// RowQueryer captures the minimal pgx query surface needed to validate accounting periods.
type RowQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CheckOpenPeriod verifies that docDate falls inside an open erp_account_period row (status = 0).
// Tenants with no configured periods (0 rows) or without the erp_account_period table are allowed.
func CheckOpenPeriod(ctx context.Context, q RowQueryer, docDate time.Time) error {
	dateStr := docDate.Format("2006-01-02")
	var hasPeriods, hasOpen, hasClosed bool
	err := q.QueryRow(ctx, `
		SELECT
			EXISTS(SELECT 1 FROM erp_account_period),
			EXISTS(
				SELECT 1
				  FROM erp_account_period
				 WHERE $1::date >= date_start
				   AND $1::date <= date_end
				   AND COALESCE(status, 0) = 0
			),
			EXISTS(
				SELECT 1
				  FROM erp_account_period
				 WHERE $1::date >= date_start
				   AND $1::date <= date_end
				   AND COALESCE(status, 0) <> 0
			)`, dateStr).Scan(&hasPeriods, &hasOpen, &hasClosed)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
			return nil
		}
		return fmt.Errorf("check accounting period: %w", err)
	}
	if !hasPeriods {
		return nil
	}
	if hasClosed {
		return fmt.Errorf("%w: %s", ErrPeriodClosed, dateStr)
	}
	if !hasOpen {
		return fmt.Errorf("%w: %s", ErrPeriodNotOpen, dateStr)
	}
	return nil
}
