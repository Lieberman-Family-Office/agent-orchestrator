package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"time"

	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// openTracedWriter is sql.Open for the writer, with the time of every statement
// on its connection added to trace. It sits in the driver because some writers
// use the connection without the store's write lock.
func openTracedWriter(driverName, dsn string, trace *sqlitestore.WriteTrace) (*sql.DB, error) {
	probe, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	connector := tracedConnector{driver: probe.Driver(), dsn: dsn, trace: trace}
	_ = probe.Close()
	return sql.OpenDB(connector), nil
}

type tracedConnector struct {
	driver driver.Driver
	dsn    string
	trace  *sqlitestore.WriteTrace
}

func (c tracedConnector) Driver() driver.Driver { return c.driver }

func (c tracedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if conn, ok := conn.(sqliteConn); ok {
		return tracedConn{conn, c.trace}, nil
	}
	return conn, nil
}

type tracedConn struct {
	sqliteConn
	trace *sqlitestore.WriteTrace
}

func (c tracedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	defer c.trace.Add(statementName(q), time.Now())
	return c.sqliteConn.ExecContext(ctx, q, args)
}

// QueryContext times a query until its rows are closed, because SQLite does the
// work as they are read.
func (c tracedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	rows, err := c.sqliteConn.QueryContext(ctx, q, args)
	if rows, ok := rows.(sqliteRows); ok && err == nil {
		return tracedRows{rows, func() { c.trace.Add(statementName(q), start) }}, nil
	}
	c.trace.Add(statementName(q), start)
	return rows, err
}

func (c tracedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	defer c.trace.Add("begin", time.Now())
	tx, err := c.sqliteConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return tracedTx{tx, c.trace}, nil
}

type tracedTx struct {
	driver.Tx
	trace *sqlitestore.WriteTrace
}

// Commit includes the checkpoint SQLite runs in it once the log is long enough.
func (t tracedTx) Commit() error {
	defer t.trace.Add("commit", time.Now())
	return t.Tx.Commit()
}

type tracedRows struct {
	sqliteRows
	done func()
}

func (r tracedRows) Close() error {
	defer r.done()
	return r.sqliteRows.Close()
}

// statementName is the name sqlc puts first in a query, or the start of the SQL
// text of a handwritten one.
func statementName(query string) string {
	if named, ok := strings.CutPrefix(query, "-- name: "); ok {
		name, _, _ := strings.Cut(named, " ")
		return name
	}
	return strings.Join(strings.Fields(query[:min(len(query), 80)]), " ")
}
