package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/pkg/errors"

	_ "github.com/go-sql-driver/mysql"
	"github.com/w6xian/sqlm"
)

type Mysql struct {
	poolConn
}

func NewMysql(opt *sqlm.Options) (Driver, error) {
	if opt == nil || opt.Server == nil {
		return nil, errors.New("mysql: options is required")
	}
	m := &Mysql{}
	m.init(opt)
	return m, nil
}

func (m *Mysql) NewConn(conn *sql.DB, isConnected bool) (sqlm.DbConn, error) {
	bound := &Mysql{}
	bound.initExternal(&m.poolConn, conn, isConnected)
	return bound, nil
}

// NewServerConn borrows a handle from the pool for the replica.
func (m *Mysql) NewServerConn(ctx context.Context, svr *sqlm.Server) (sqlm.DbConn, error) {
	bound := &Mysql{}
	if err := m.bindReplica(&bound.poolConn, ctx, svr, openMysql); err != nil {
		return nil, err
	}
	return bound, nil
}

func (m *Mysql) Connect(ctx context.Context) (sqlm.DbConn, error) {
	bound := &Mysql{}
	if err := m.bind(&bound.poolConn, ctx, m.conf, m.slot, openMysql); err != nil {
		return nil, err
	}
	return bound, nil
}

func openMysql(ctx context.Context, conf *sqlm.Server) (*sql.DB, error) {
	conn, err := sql.Open(conf.Protocol, mysqlSource(conf))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open db with protocol: %s", conf.Protocol)
	}
	applyPool(conn, conf)
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// mysqlSource builds the DSN, supporting both tcp hosts and unix sockets.
func mysqlSource(conf *sqlm.Server) string {
	if strings.HasPrefix(conf.Host, "unix:") {
		socketPath := strings.TrimPrefix(conf.Host, "unix:")
		return fmt.Sprintf("%s:%s@unix(%s)/%s?charset=%s", conf.Username, conf.Password, socketPath, conf.Database, conf.Charset)
	}
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s", conf.Username, conf.Password, conf.Host, conf.Port, conf.Database, conf.Charset)
}
