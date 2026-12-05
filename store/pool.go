package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w6xian/sqlm"
)

const poolStartupTimeout = 5 * time.Second

type poolOpener func(context.Context, *sqlm.Server) (*sql.DB, error)

type poolAttempt struct {
	done          chan struct{}
	err           error
	callerStopped bool
}

type poolSlot struct {
	db      atomic.Pointer[sql.DB]
	attempt *poolAttempt // protected by poolSet.mu
}

type poolSet struct {
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	primary  poolSlot
	replicas map[sqlm.Server]*poolSlot
}

func newPoolSet() *poolSet {
	ctx, cancel := context.WithCancel(context.Background())
	return &poolSet{ctx: ctx, cancel: cancel}
}

func (p *poolSet) replica(conf sqlm.Server) (*poolSlot, error) {
	// 表前缀只影响 SQL 组装，不需要单独建立物理连接池。
	conf.Pretable = ""
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return nil, sqlm.ErrConnectionClosed
	}
	if p.replicas == nil {
		p.replicas = make(map[sqlm.Server]*poolSlot)
	}
	slot := p.replicas[conf]
	if slot == nil {
		slot = &poolSlot{}
		p.replicas[conf] = slot
	}
	return slot, nil
}

func (p *poolSet) connect(ctx context.Context, slot *poolSlot, conf *sqlm.Server, open poolOpener) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if slot.db.Load() != nil {
			return nil
		}

		p.mu.Lock()
		if p.ctx.Err() != nil {
			p.mu.Unlock()
			return sqlm.ErrConnectionClosed
		}
		if slot.db.Load() != nil {
			p.mu.Unlock()
			return nil
		}
		if attempt := slot.attempt; attempt != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-p.ctx.Done():
				return sqlm.ErrConnectionClosed
			case <-attempt.done:
				// 首个请求取消不应拖累仍在等待的请求。
				if attempt.callerStopped {
					continue
				}
				return attempt.err
			}
		}
		attempt := &poolAttempt{done: make(chan struct{})}
		slot.attempt = attempt
		p.mu.Unlock()

		// 建连不占全局锁，让不同从库独立初始化，并允许各请求自行取消等待。
		startup, cancel := context.WithTimeout(ctx, poolStartupTimeout)
		stop := context.AfterFunc(p.ctx, cancel)
		db, err := open(startup, conf)
		stop()
		cancel()

		p.mu.Lock()
		if p.ctx.Err() != nil {
			err = sqlm.ErrConnectionClosed
		}
		if err == nil {
			slot.db.Store(db)
		}
		attempt.err = err
		attempt.callerStopped = err != nil && ctx.Err() != nil
		slot.attempt = nil
		close(attempt.done)
		p.mu.Unlock()
		if err != nil && db != nil {
			_ = db.Close()
		}
		return err
	}
}

func (p *poolSet) close(external *sql.DB) error {
	p.mu.Lock()
	p.cancel()
	primary := p.primary.db.Swap(nil)
	if primary == nil {
		primary = external
	}
	pools := []*sql.DB{primary}
	for _, slot := range p.replicas {
		pools = append(pools, slot.db.Swap(nil))
	}
	p.replicas = nil
	p.mu.Unlock()

	var err error
	for _, db := range pools {
		if db != nil {
			err = errors.Join(err, db.Close())
		}
	}
	return err
}

// poolConn separates request context from pool ownership. Only the driver
// created by a constructor owns the pools; Connect returns a borrowed handle.
type poolConn struct {
	options *sqlm.Options
	conf    *sqlm.Server
	pools   *poolSet
	slot    *poolSlot
	ctx     context.Context
	owner   bool
	closed  atomic.Bool
	raw     *sql.DB // supplied explicitly via NewConn
}

func (m *poolConn) init(opts *sqlm.Options) {
	opts.Logger()
	p := newPoolSet()
	*m = poolConn{options: opts, conf: opts.Server, pools: p, slot: &p.primary, owner: true}
}

func (m *poolConn) initExternal(src *poolConn, conn *sql.DB, ready bool) {
	m.init(src.options)
	m.raw = conn
	if ready {
		m.slot.db.Store(conn)
	}
}

func (m *poolConn) bind(dst *poolConn, ctx context.Context, conf *sqlm.Server, slot *poolSlot, open poolOpener) error {
	ctx = ctxOrBackground(ctx)
	if m.closed.Load() {
		return sqlm.ErrConnectionClosed
	}
	if slot == nil {
		return sqlm.ErrNoConnection
	}
	if m.raw != nil && slot == m.slot {
		open = func(ctx context.Context, _ *sqlm.Server) (*sql.DB, error) {
			if err := m.raw.PingContext(ctx); err != nil {
				return nil, err
			}
			return m.raw, nil
		}
	}
	if err := m.pools.connect(ctx, slot, conf, open); err != nil {
		return err
	}
	opts := m.options
	if conf != m.conf {
		opts = cloneOptions(opts, conf)
	}
	*dst = poolConn{options: opts, conf: conf, pools: m.pools, slot: slot, ctx: ctx}
	return nil
}

func (m *poolConn) bindReplica(dst *poolConn, ctx context.Context, conf *sqlm.Server, open poolOpener) error {
	if conf == nil {
		return errors.New("sqlm: server config is nil")
	}
	if m.closed.Load() {
		return sqlm.ErrConnectionClosed
	}
	if m.pools == nil {
		return sqlm.ErrNoConnection
	}
	slot, err := m.pools.replica(*conf)
	if err != nil {
		return err
	}
	return m.bind(dst, ctx, conf, slot, open)
}

func (m *poolConn) Conf() *sqlm.Server              { return m.conf }
func (m *poolConn) Options() *sqlm.Options          { return m.options }
func (m *poolConn) WithContext(ctx context.Context) { m.ctx = ctxOrBackground(ctx) }

func (m *poolConn) Conn() (*sql.DB, error) {
	if m.closed.Load() {
		return nil, sqlm.ErrConnectionClosed
	}
	if m.slot == nil {
		return nil, sqlm.ErrNoConnection
	}
	if conn := m.slot.db.Load(); conn != nil {
		return conn, nil
	}
	if m.pools.ctx.Err() != nil {
		return nil, sqlm.ErrConnectionClosed
	}
	if m.raw != nil {
		return m.raw, nil
	}
	return nil, sqlm.ErrNoConnection
}

func (m *poolConn) Close() error {
	if m.closed.Swap(true) || !m.owner {
		return nil
	}
	return m.pools.close(m.raw)
}

func (m *poolConn) check() error {
	_, err := m.Conn()
	return err
}

func (m *poolConn) Ping() error {
	db, err := m.Conn()
	if err != nil {
		return err
	}
	return db.PingContext(ctxOrBackground(m.ctx))
}

func (m *poolConn) Prepare(query string) (*sql.Stmt, error) {
	db, err := m.Conn()
	if err != nil {
		return nil, err
	}
	return db.PrepareContext(ctxOrBackground(m.ctx), query)
}

func (m *poolConn) Delete(query string, args ...any) (*sql.Rows, error) {
	return m.Query(query, args...)
}

func (m *poolConn) Query(query string, args ...any) (*sql.Rows, error) {
	db, err := m.Conn()
	if err != nil {
		return nil, err
	}
	return db.QueryContext(ctxOrBackground(m.ctx), query, args...)
}

func (m *poolConn) Exec(query string, args ...any) (sql.Result, error) {
	db, err := m.Conn()
	if err != nil {
		return nil, err
	}
	return db.ExecContext(ctxOrBackground(m.ctx), query, args...)
}

func (m *poolConn) Insert(table string, columns []string, data []any) (int64, error) {
	if len(columns) != len(data) {
		return 0, sqlm.ErrColumnsNotMatched
	}
	result, err := m.Exec(insertSQL(table, columns, 1), data...)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (m *poolConn) Inserts(table string, columns []string, data [][]any) (int64, error) {
	values, err := flattenValues(len(columns), data)
	if err != nil {
		return 0, err
	}
	result, err := m.Exec(insertSQL(table, columns, len(data)), values...)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}
