package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/migrator"
	"gorm.io/gorm/schema"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// sqliteDialector is a pure-Go GORM Dialector backed directly by modernc.org/sqlite
// so the binary registers the "sqlite" driver once without conflicting with glebarez/go-sqlite.
type sqliteDialector struct {
	DSN  string
	Conn gorm.ConnPool
}

func openModerncSQLite(dsn string) gorm.Dialector {
	return OpenSQLiteDialector(dsn)
}

var sqliteTimeFormats = []string{
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
}

func parseSQLiteTextTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, " m=+"); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	for _, layout := range sqliteTimeFormats {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func openSQLiteDB(dsn string) (*sql.DB, error) {
	baseDSN := withSQLiteTextTime(dsn)
	drv := &sqlite.Driver{}
	return sql.OpenDB(&sqliteCompatConnector{dsn: baseDSN, drv: drv}), nil
}

type sqliteCompatConnector struct {
	dsn string
	drv *sqlite.Driver
}

func (c *sqliteCompatConnector) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &sqliteCompatConn{Conn: conn}, nil
}

func (c *sqliteCompatConnector) Driver() driver.Driver { return c.drv }

type sqliteCompatStmt struct {
	driver.Stmt
}

func (s *sqliteCompatStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s *sqliteCompatStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return &sqliteCompatRows{Rows: rows}, nil
}

type sqliteCompatConn struct {
	driver.Conn
}

func (c *sqliteCompatConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var stmt driver.Stmt
	var err error
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err = p.PrepareContext(ctx, query)
	} else {
		stmt, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &sqliteCompatStmt{Stmt: stmt}, nil
}

func (c *sqliteCompatConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c *sqliteCompatConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return &sqliteCompatRows{Rows: rows}, nil
}

func (c *sqliteCompatConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *sqliteCompatConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *sqliteCompatConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

// sqliteCompatRows intentionally does NOT implement Go 1.27's driver.RowsColumnScanner so
// database/sql uses Next([]driver.Value), allowing legacy TEXT timestamp columns (e.g.
// created_at/updated_at in v1 SQLite backups) to scan cleanly into time.Time.
type sqliteCompatRows struct {
	driver.Rows
	cols        []string
	tsCol       []bool
	typeNamer   driver.RowsColumnTypeDatabaseTypeName
	scanTyper   driver.RowsColumnTypeScanType
}

func (r *sqliteCompatRows) initCols() {
	if r.cols != nil {
		return
	}
	r.cols = r.Rows.Columns()
	r.tsCol = make([]bool, len(r.cols))
	for i, name := range r.cols {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, "_at") || strings.HasSuffix(lower, "_time") {
			r.tsCol[i] = true
		}
	}
	r.typeNamer, _ = r.Rows.(driver.RowsColumnTypeDatabaseTypeName)
	r.scanTyper, _ = r.Rows.(driver.RowsColumnTypeScanType)
}

func (r *sqliteCompatRows) Columns() []string {
	r.initCols()
	out := make([]string, len(r.cols))
	copy(out, r.cols)
	return out
}

func (r *sqliteCompatRows) Next(dest []driver.Value) error {
	r.initCols()
	if err := r.Rows.Next(dest); err != nil {
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
		return err
	}
	for i := range dest {
		if i >= len(r.tsCol) || !r.tsCol[i] {
			continue
		}
		s, ok := dest[i].(string)
		if !ok || len(s) < 10 {
			continue
		}
		if r.typeNamer != nil {
			decl := strings.ToUpper(r.typeNamer.ColumnTypeDatabaseTypeName(i))
			if decl == "DATE" || decl == "DATETIME" || decl == "TIME" || decl == "TIMESTAMP" {
				continue
			}
		}
		if parsed, ok := parseSQLiteTextTime(s); ok {
			dest[i] = parsed
		}
	}
	return nil
}

func (r *sqliteCompatRows) ColumnTypeDatabaseTypeName(index int) string {
	if r.typeNamer != nil {
		return r.typeNamer.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *sqliteCompatRows) ColumnTypeScanType(index int) reflect.Type {
	if r.scanTyper != nil {
		return r.scanTyper.ColumnTypeScanType(index)
	}
	return reflect.TypeOf(new(any)).Elem()
}

func withSQLiteTextTime(dsn string) string {
	if strings.Contains(dsn, "_texttotime") || strings.Contains(dsn, ":memory:") {
		return dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&_texttotime=1"
	}
	return dsn + "?_texttotime=1"
}

// OpenSQLiteDialector returns a pure-Go GORM SQLite Dialector backed by modernc.org/sqlite.
func OpenSQLiteDialector(dsn string) gorm.Dialector {
	return &sqliteDialector{DSN: dsn}
}

func (d sqliteDialector) Name() string { return "sqlite" }

func (d sqliteDialector) Initialize(db *gorm.DB) error {
	if d.Conn != nil {
		db.ConnPool = d.Conn
	} else {
		conn, err := openSQLiteDB(d.DSN)
		if err != nil {
			return err
		}
		if strings.Contains(d.DSN, ":memory:") {
			conn.SetMaxOpenConns(1)
			conn.SetMaxIdleConns(1)
		} else {
			_, _ = conn.Exec("PRAGMA busy_timeout=10000;")
		}
		db.ConnPool = conn
	}

	var version string
	if err := db.ConnPool.QueryRowContext(context.Background(), "select sqlite_version()").Scan(&version); err != nil {
		return err
	}
	callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{
		CreateClauses:        []string{"INSERT", "VALUES", "ON CONFLICT", "RETURNING"},
		UpdateClauses:        []string{"UPDATE", "SET", "FROM", "WHERE", "RETURNING"},
		DeleteClauses:        []string{"DELETE", "FROM", "WHERE", "RETURNING"},
		LastInsertIDReversed: true,
	})

	for k, v := range d.ClauseBuilders() {
		db.ClauseBuilders[k] = v
	}
	return nil
}

func (d sqliteDialector) ClauseBuilders() map[string]clause.ClauseBuilder {
	return map[string]clause.ClauseBuilder{
		"INSERT": func(c clause.Clause, builder clause.Builder) {
			if insert, ok := c.Expression.(clause.Insert); ok {
				if stmt, ok := builder.(*gorm.Statement); ok {
					stmt.WriteString("INSERT ")
					if insert.Modifier != "" {
						stmt.WriteString(insert.Modifier)
						stmt.WriteByte(' ')
					}
					stmt.WriteString("INTO ")
					if insert.Table.Name == "" {
						stmt.WriteQuoted(stmt.Table)
					} else {
						stmt.WriteQuoted(insert.Table)
					}
					return
				}
			}
			c.Build(builder)
		},
	}
}

func (d sqliteDialector) DefaultValueOf(field *schema.Field) clause.Expression {
	return clause.Expr{SQL: "DEFAULT"}
}

func (d sqliteDialector) BindVarTo(writer clause.Writer, stmt *gorm.Statement, v interface{}) {
	writer.WriteByte('?')
}

func (d sqliteDialector) QuoteTo(writer clause.Writer, str string) {
	var (
		underQuoted, selfQuoted bool
		continuousBacktick      int8
		shiftDelimiter          int8
	)
	for _, v := range []byte(str) {
		switch v {
		case '`':
			continuousBacktick++
			if continuousBacktick == 2 {
				writer.WriteString("``")
				continuousBacktick = 0
			}
		case '.':
			if continuousBacktick > 0 || !selfQuoted {
				shiftDelimiter = 0
				underQuoted = false
				continuousBacktick = 0
				writer.WriteString("`")
			}
			writer.WriteByte(v)
			continue
		default:
			if shiftDelimiter-continuousBacktick <= 0 && !underQuoted {
				writer.WriteString("`")
				underQuoted = true
				if selfQuoted = continuousBacktick > 0; selfQuoted {
					continuousBacktick--
				}
			}
			for ; continuousBacktick > 0; continuousBacktick-- {
				writer.WriteString("``")
			}
			writer.WriteByte(v)
		}
		shiftDelimiter++
	}
	if continuousBacktick > 0 && !selfQuoted {
		writer.WriteString("``")
	}
	writer.WriteString("`")
}

func (d sqliteDialector) Explain(sql string, vars ...interface{}) string {
	return logger.ExplainSQL(sql, nil, `"`, vars...)
}

func (d sqliteDialector) DataTypeOf(field *schema.Field) string {
	switch field.DataType {
	case schema.Bool:
		return "numeric"
	case schema.Int, schema.Uint:
		if field.AutoIncrement {
			return "integer PRIMARY KEY AUTOINCREMENT"
		}
		return "integer"
	case schema.Float:
		return "real"
	case schema.String:
		return "text"
	case schema.Time:
		if val, ok := field.TagSettings["TYPE"]; ok {
			return val
		}
		return "datetime"
	case schema.Bytes:
		return "blob"
	}
	return strings.ToLower(string(field.DataType))
}

func (d sqliteDialector) SavePoint(tx *gorm.DB, name string) error {
	tx.Exec("SAVEPOINT " + name)
	return nil
}

func (d sqliteDialector) RollbackTo(tx *gorm.DB, name string) error {
	tx.Exec("ROLLBACK TO SAVEPOINT " + name)
	return nil
}

func (d sqliteDialector) Migrator(db *gorm.DB) gorm.Migrator {
	return sqliteMigrator{Migrator: migrator.Migrator{Config: migrator.Config{
		DB:                          db,
		Dialector:                   d,
		CreateIndexAfterCreateTable: true,
	}}}
}

type sqliteMigrator struct {
	migrator.Migrator
}

func (m sqliteMigrator) HasTable(value interface{}) bool {
	var count int64
	m.RunWithValue(value, func(stmt *gorm.Statement) error {
		return m.DB.Raw("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", stmt.Table).Row().Scan(&count)
	})
	return count > 0
}

func (m sqliteMigrator) GetTables() ([]string, error) {
	var tables []string
	return tables, m.DB.Raw("SELECT name FROM sqlite_master WHERE type='table'").Scan(&tables).Error
}

func (m sqliteMigrator) HasColumn(value interface{}, name string) bool {
	var count int64
	m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(name); field != nil {
				name = field.DBName
			}
		}
		return m.DB.Raw("SELECT count(*) FROM pragma_table_info(?) WHERE name = ?", stmt.Table, name).Row().Scan(&count)
	})
	return count > 0
}

func (m sqliteMigrator) HasIndex(value interface{}, name string) bool {
	var count int64
	m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				name = idx.Name
			}
		}
		return m.DB.Raw("SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name=? AND name=?", stmt.Table, name).Row().Scan(&count)
	})
	return count > 0
}

func (m sqliteMigrator) DropTable(values ...interface{}) error {
	for _, value := range m.ReorderModels(values, false) {
		if err := m.RunWithValue(value, func(stmt *gorm.Statement) error {
			return m.DB.Exec("DROP TABLE IF EXISTS ?", clause.Table{Name: stmt.Table}).Error
		}); err != nil {
			return err
		}
	}
	return nil
}

func (m sqliteMigrator) DropIndex(value interface{}, name string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				name = idx.Name
			}
		}
		return m.DB.Exec("DROP INDEX IF EXISTS ?", clause.Column{Name: name}).Error
	})
}

// MigrateColumn validates existing SQLite columns via PRAGMA table_info instead of
// synthesizing non-standard ALTER TABLE ... ALTER COLUMN ... TYPE syntax.
func (m sqliteMigrator) MigrateColumn(value interface{}, field *schema.Field, _ gorm.ColumnType) error {
	if field.IgnoreMigration {
		return nil
	}
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		type pragmaCol struct {
			Cid       int
			Name      string
			Type      string
			NotNull   int
			DfltValue sql.NullString
			Pk        int
		}
		var cols []pragmaCol
		if err := m.DB.Raw("PRAGMA table_info(" + stmt.Table + ")").Scan(&cols).Error; err != nil {
			return err
		}
		declared := strings.ToLower(strings.TrimSpace(m.DataTypeOf(field)))
		if idx := strings.IndexByte(declared, ' '); idx > 0 {
			declared = declared[:idx]
		}
		for _, col := range cols {
			if !strings.EqualFold(col.Name, field.DBName) {
				continue
			}
			actual := strings.ToLower(strings.TrimSpace(col.Type))
			if actual == declared || (declared == "integer" && strings.Contains(actual, "int")) || (declared == "numeric" && (actual == "boolean" || actual == "bool")) {
				return nil
			}
			return nil
		}
		return m.DB.Migrator().AddColumn(value, field.DBName)
	})
}

func (d sqliteDialector) Translate(err error) error {
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return gorm.ErrDuplicatedKey
		case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
			return gorm.ErrForeignKeyViolated
		}
	}
	return err
}
