package db

import (
	"context"
	"database/sql"
)

// connDBTX adapts a dedicated *sql.Conn to the DBTX interface so the
// regular query helpers can run inside a manually managed transaction.
type connDBTX struct {
	ctx context.Context
	c   *sql.Conn
}

func (a connDBTX) Exec(query string, args ...any) (sql.Result, error) {
	return a.c.ExecContext(a.ctx, query, args...)
}

func (a connDBTX) Query(query string, args ...any) (*sql.Rows, error) {
	return a.c.QueryContext(a.ctx, query, args...)
}

func (a connDBTX) QueryRow(query string, args ...any) *sql.Row {
	return a.c.QueryRowContext(a.ctx, query, args...)
}

// RunImmediateTx runs fn inside a BEGIN IMMEDIATE transaction on a
// dedicated connection and commits when fn returns nil.
//
// It exists for count-then-act invariants (audit C1, the forwarding
// quotas): a deferred transaction reads a snapshot and only upgrades
// to a write lock later, so two concurrent creators could both count
// the same pre-limit total and both insert. BEGIN IMMEDIATE takes the
// database write lock up front, which serializes the whole
// count+insert section against every other writer; combined with the
// busy_timeout pragma, contenders wait instead of erroring, and the
// count they read inside is the committed truth.
func RunImmediateTx(ctx context.Context, d *sql.DB, fn func(tx DBTX) error) error {
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	tx := connDBTX{ctx: ctx, c: conn}
	if err := fn(tx); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	return nil
}
