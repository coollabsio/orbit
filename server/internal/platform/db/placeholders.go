package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"

	"modernc.org/sqlite"
)

// SQLite numbers $N placeholders by name: the parser looks each one up in a list of all names, and modernc asks
// for the name of every parameter at bind time, another scan of that list. A statement's cost so grows with the
// square of its placeholders (an INSERT of 2,000 values: 11.4 ms, against 0.7 ms with ?). The SQLite connections of Open therefore
// send plain positional ? placeholders, which SQLite numbers in order without a list, and bind the values in
// the order of their placeholders. Postgres connections are not wrapped.

// positionalSQL rewrites the $N placeholders of query to ?, and returns for each ? the N it stands for. ok is
// false when the query has no $N placeholder, or anything that makes the rewrite unsure: a ?, :name or @name
// parameter, a $ that is not $1…, a $N that SQLite would read as a longer name ($1abc, $1::x, $1(…)), an
// unterminated quote or comment, or a second statement (modernc binds the same values to each statement).
func positionalSQL(query string) (rewritten string, order []int, ok bool) {
	var b strings.Builder
	b.Grow(len(query))
	last := 0 // query[last:] is not written to b yet
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			end := closingQuote(query, i+1, c)
			if end < 0 {
				return "", nil, false
			}
			i = end + 1
		case c == '[':
			end := strings.IndexByte(query[i+1:], ']')
			if end < 0 {
				return "", nil, false
			}
			i += end + 2
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			end := strings.IndexByte(query[i:], '\n')
			if end < 0 {
				i = len(query)
			} else {
				i += end + 1
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			end := strings.Index(query[i+2:], "*/")
			if end < 0 {
				return "", nil, false
			}
			i += end + 4
		case c == ';':
			if strings.TrimSpace(query[i+1:]) != "" {
				return "", nil, false
			}
			i++
		case c == '?':
			return "", nil, false
		case (c == ':' || c == '@') && i+1 < len(query) && (isIdentifierByte(query[i+1]) || query[i+1] == ':'):
			return "", nil, false
		case c == '$':
			end, n := i+1, 0
			for end < len(query) && query[end] >= '0' && query[end] <= '9' {
				n = n*10 + int(query[end]-'0')
				end++
			}
			// 1 to 5 digits without a leading 0: SQLite allows at most 32766 parameters.
			if end == i+1 || query[i+1] == '0' || end-i > 6 {
				return "", nil, false
			}
			if end < len(query) {
				next := query[end]
				if isIdentifierByte(next) || next == '(' || next == ':' && end+1 < len(query) && query[end+1] == ':' {
					return "", nil, false
				}
			}
			b.WriteString(query[last:i])
			b.WriteByte('?')
			order = append(order, n)
			last, i = end, end
		case isIdentifierByte(c):
			// A word, a number or an identifier: a $ inside one is part of it.
			for i < len(query) && isIdentifierByte(query[i]) {
				i++
			}
		default:
			i++
		}
	}
	if order == nil {
		return "", nil, false
	}
	b.WriteString(query[last:])
	return b.String(), order, true
}

// closingQuote is the index of the quote that ends a quoted text starting at from; a doubled quote is part of
// the text. -1 when the text does not end.
func closingQuote(query string, from int, quote byte) int {
	for i := from; i < len(query); i++ {
		if query[i] != quote {
			continue
		}
		if i+1 < len(query) && query[i+1] == quote {
			i++
			continue
		}
		return i
	}
	return -1
}

// isIdentifierByte is SQLite's IdChar: a byte that continues an identifier (and a $N name).
func isIdentifierByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 0x80
}

// positionalArgs are the values of args in the order of a positionalSQL rewrite. ok is false when args do not
// fit it: named values, or a $N with no value (the driver then reports the error of the original query).
func positionalArgs(order []int, args []driver.NamedValue) ([]driver.NamedValue, bool) {
	for _, arg := range args {
		if arg.Name != "" {
			return nil, false
		}
	}
	values := make([]driver.NamedValue, len(order))
	for k, n := range order {
		if n > len(args) || args[n-1].Ordinal != n {
			return nil, false
		}
		values[k] = driver.NamedValue{Ordinal: k + 1, Value: args[n-1].Value}
	}
	return values, true
}

// positional rewrites query and args for SQLite, or returns them as they are.
func positional(query string, args []driver.NamedValue) (string, []driver.NamedValue) {
	if len(args) == 0 {
		return query, args
	}
	rewritten, order, ok := positionalSQL(query)
	if !ok {
		return query, args
	}
	values, ok := positionalArgs(order, args)
	if !ok {
		return query, args
	}
	return rewritten, values
}

// sqliteConnector opens modernc connections wrapped in positionalConn.
type sqliteConnector struct{ driver.Connector }

func newSqliteConnector(dsn string) (driver.Connector, error) {
	base, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sqliteConnector{base}, nil
}

func (c sqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &positionalConn{conn: conn.(sqliteDriverConn)}, nil
}

// sqliteDriverConn is the part of a modernc connection that database/sql uses (see sqlite.NewConnector).
type sqliteDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

// positionalConn is a modernc connection whose statements use positional placeholders.
type positionalConn struct{ conn sqliteDriverConn }

func (c *positionalConn) Unwrap() driver.Conn { return c.conn }

func (c *positionalConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *positionalConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	rewritten, order, ok := positionalSQL(query)
	if !ok {
		return c.conn.PrepareContext(ctx, query)
	}
	stmt, err := c.conn.PrepareContext(ctx, rewritten)
	if err != nil {
		return nil, err
	}
	return &positionalStmt{Stmt: stmt, order: order}, nil
}

func (c *positionalConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	query, args = positional(query, args)
	return c.conn.ExecContext(ctx, query, args)
}

func (c *positionalConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	query, args = positional(query, args)
	return c.conn.QueryContext(ctx, query, args)
}

func (c *positionalConn) Close() error              { return c.conn.Close() }
func (c *positionalConn) Begin() (driver.Tx, error) { return c.conn.Begin() }
func (c *positionalConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.conn.BeginTx(ctx, opts)
}
func (c *positionalConn) Ping(ctx context.Context) error         { return c.conn.Ping(ctx) }
func (c *positionalConn) ResetSession(ctx context.Context) error { return c.conn.ResetSession(ctx) }
func (c *positionalConn) IsValid() bool                          { return c.conn.IsValid() }

// positionalStmt is a statement prepared from a positionalSQL rewrite; it binds the values in that order.
type positionalStmt struct {
	driver.Stmt
	order []int
}

// NumInput is unknown (-1, like modernc): the caller passes the values of $N, not of each ?.
func (s *positionalStmt) NumInput() int { return -1 }

func (s *positionalStmt) values(args []driver.NamedValue) ([]driver.NamedValue, error) {
	values, ok := positionalArgs(s.order, args)
	if !ok {
		return nil, errPositionalArgs
	}
	return values, nil
}

var errPositionalArgs = errors.New("sqlite: the values do not match the $N placeholders of the statement")

func (s *positionalStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	values, err := s.values(args)
	if err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, values)
}

func (s *positionalStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	values, err := s.values(args)
	if err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, values)
}
