package smlperiod

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type fakePeriodQueryer struct {
	hasPeriods bool
	hasOpen    bool
	hasClosed  bool
	err        error
	lastSQL    string
	lastArgs   []any
}

func (f *fakePeriodQueryer) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.lastSQL = sql
	f.lastArgs = args
	return fakePeriodRow{
		hasPeriods: f.hasPeriods,
		hasOpen:    f.hasOpen,
		hasClosed:  f.hasClosed,
		err:        f.err,
	}
}

type fakePeriodRow struct {
	hasPeriods bool
	hasOpen    bool
	hasClosed  bool
	err        error
}

func (r fakePeriodRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*bool) = r.hasPeriods
	*dest[1].(*bool) = r.hasOpen
	*dest[2].(*bool) = r.hasClosed
	return nil
}

func TestCheckOpenPeriod(t *testing.T) {
	docDate := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

	t.Run("empty table allows document", func(t *testing.T) {
		q := &fakePeriodQueryer{hasPeriods: false}
		if err := CheckOpenPeriod(context.Background(), q, docDate); err != nil {
			t.Fatalf("unexpected error for empty erp_account_period: %v", err)
		}
		if len(q.lastArgs) != 1 || q.lastArgs[0] != "2026-11-20" {
			t.Fatalf("args=%v, want [2026-11-20]", q.lastArgs)
		}
	})

	t.Run("open period allows document", func(t *testing.T) {
		q := &fakePeriodQueryer{hasPeriods: true, hasOpen: true, hasClosed: false}
		if err := CheckOpenPeriod(context.Background(), q, docDate); err != nil {
			t.Fatalf("unexpected error for open period: %v", err)
		}
	})

	t.Run("closed period fails with ErrPeriodClosed", func(t *testing.T) {
		q := &fakePeriodQueryer{hasPeriods: true, hasOpen: false, hasClosed: true}
		err := CheckOpenPeriod(context.Background(), q, docDate)
		if !errors.Is(err, ErrPeriodClosed) {
			t.Fatalf("err=%v, want ErrPeriodClosed", err)
		}
	})

	t.Run("overlapping open and closed period fails closed with ErrPeriodClosed", func(t *testing.T) {
		q := &fakePeriodQueryer{hasPeriods: true, hasOpen: true, hasClosed: true}
		err := CheckOpenPeriod(context.Background(), q, docDate)
		if !errors.Is(err, ErrPeriodClosed) {
			t.Fatalf("err=%v, want ErrPeriodClosed", err)
		}
	})

	t.Run("date outside configured periods fails with ErrPeriodNotOpen", func(t *testing.T) {
		q := &fakePeriodQueryer{hasPeriods: true, hasOpen: false, hasClosed: false}
		err := CheckOpenPeriod(context.Background(), q, docDate)
		if !errors.Is(err, ErrPeriodNotOpen) {
			t.Fatalf("err=%v, want ErrPeriodNotOpen", err)
		}
	})

	t.Run("missing erp_account_period table allows document", func(t *testing.T) {
		q := &fakePeriodQueryer{err: &pgconn.PgError{Code: "42P01", Message: "relation \"erp_account_period\" does not exist"}}
		if err := CheckOpenPeriod(context.Background(), q, docDate); err != nil {
			t.Fatalf("unexpected error when table is undefined: %v", err)
		}
	})

	t.Run("unexpected database error propagates without mapping to period error", func(t *testing.T) {
		dbErr := errors.New("connection reset by peer")
		q := &fakePeriodQueryer{err: dbErr}
		err := CheckOpenPeriod(context.Background(), q, docDate)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if errors.Is(err, ErrPeriodClosed) || errors.Is(err, ErrPeriodNotOpen) {
			t.Fatalf("unexpected period sentinel for DB error: %v", err)
		}
		if !errors.Is(err, dbErr) {
			t.Fatalf("err=%v, want wrapped %v", err, dbErr)
		}
	})
}
