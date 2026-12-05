package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"

	"github.com/pkg/errors"

	// Import the SQLite driver.
	"github.com/w6xian/sqlm"
	_ "modernc.org/sqlite"
)

type Sqlite struct {
	poolConn
}

func NewSqlite(opt *sqlm.Options) (*Sqlite, error) {
	if opt == nil || opt.Server == nil {
		return nil, errors.New("sqlite: options is required")
	}
	m := &Sqlite{}
	m.init(opt)
	return m, nil
}

func (m *Sqlite) NewConn(conn *sql.DB, isConnected bool) (sqlm.DbConn, error) {
	bound := &Sqlite{}
	bound.initExternal(&m.poolConn, conn, isConnected)
	return bound, nil
}

// NewServerConn borrows a handle from the pool for the replica.
func (m *Sqlite) NewServerConn(ctx context.Context, svr *sqlm.Server) (sqlm.DbConn, error) {
	bound := &Sqlite{}
	if err := m.bindReplica(&bound.poolConn, ctx, svr, openSqlite); err != nil {
		return nil, err
	}
	return bound, nil
}

func cloneOptions(src *sqlm.Options, svr *sqlm.Server) *sqlm.Options {
	opts := &sqlm.Options{
		Name:    src.Name,
		Server:  svr,
		Slavers: src.Slavers,
		Mode:    src.Mode,
		Data:    src.Data,
	}
	opts.SetLogger(src.Logger())
	return opts
}

func (m *Sqlite) Connect(ctx context.Context) (sqlm.DbConn, error) {
	bound := &Sqlite{}
	if err := m.bind(&bound.poolConn, ctx, m.conf, m.slot, openSqlite); err != nil {
		return nil, err
	}
	return bound, nil
}

func openSqlite(ctx context.Context, conf *sqlm.Server) (*sql.DB, error) {
	conn, err := sql.Open(conf.Protocol, sqliteSource(conf.DSN))
	if err != nil {
		return nil, errors.Wrap(err, "failed to open sqlite")
	}
	if sqliteMemoryDSN(conf.DSN) {
		// 内存库随物理连接关闭而消失，不能按文件库的配置淘汰连接。
		conn.SetMaxOpenConns(1)
		conn.SetMaxIdleConns(1)
	} else {
		applyPool(conn, conf)
	}
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func sqliteMemoryDSN(dsn string) bool {
	path, query, _ := strings.Cut(dsn, "?")
	if path == ":memory:" {
		return true
	}
	if !strings.HasPrefix(path, "file:") {
		return false
	}
	name, _ := url.PathUnescape(strings.TrimPrefix(path, "file:"))
	params, _ := url.ParseQuery(query)
	return name == ":memory:" || params.Get("mode") == "memory"
}

// sqliteSource appends the recommended pragmas, keeping any query already
// present in the DSN intact.
func sqliteSource(dsn string) string {
	pragma := "_pragma=foreign_keys(0)&_pragma=busy_timeout(10000)"
	if !sqliteMemoryDSN(dsn) {
		pragma += "&_pragma=journal_mode(WAL)"
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&" + pragma
	}
	return fmt.Sprintf("%s?%s", dsn, pragma)
}
