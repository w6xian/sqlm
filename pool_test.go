package sqlm_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/w6xian/sqlm"
	"github.com/w6xian/sqlm/store"
)

var poolTestSeq atomic.Uint64

func registerPoolTest(t testing.TB, ds string, replicas ...string) (store.Driver, string) {
	t.Helper()
	name := fmt.Sprintf("%s_%d", t.Name(), poolTestSeq.Add(1))
	opt, err := sqlm.NewOptionsWithServer(sqlm.Server{
		Protocol: "sqlite", DSN: ds, MaxOpenConns: 4,
		MaxIdleConns: 2, MaxLifetime: int(time.Millisecond),
	}, name)
	require.NoError(t, err)
	for _, replica := range replicas {
		opt.AddSlave(&sqlm.Server{Protocol: "sqlite", DSN: replica})
	}
	drv, err := store.NewDriver(opt)
	require.NoError(t, err)
	require.True(t, sqlm.Use(drv))
	t.Cleanup(func() { _ = drv.Close() })
	return drv, name
}

func TestPoolConcurrentFirstConnect(t *testing.T) {
	drv, _ := registerPoolTest(t, filepath.Join(t.TempDir(), "primary.db"))
	const readers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	pools := make(chan *sql.DB, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			handle, err := drv.Connect(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			raw, err := handle.Conn()
			if err != nil {
				t.Error(err)
				return
			}
			pools <- raw
		}()
	}
	close(start)
	wg.Wait()
	close(pools)
	require.Len(t, pools, readers)
	first := <-pools
	for pool := range pools {
		if pool != first {
			_ = pool.Close()
		}
		if pool != first {
			t.Errorf("two pools were initialized: %p and %p", first, pool)
		}
	}
}

func TestPoolReplicaReuseAndCloseIsolation(t *testing.T) {
	dir := t.TempDir()
	drv, name := registerPoolTest(t, filepath.Join(dir, "primary.db"), filepath.Join(dir, "replica.db"))
	ctx := context.Background()
	master := sqlm.NewInstance(ctx, name)
	sibling := sqlm.NewInstance(ctx, name)
	slave := sqlm.SlaverOf(ctx, name)
	otherSlave := sqlm.SlaverOf(ctx, name)
	masterPool, err := master.Conn()
	require.NoError(t, err)
	replicaPool, err := slave.Conn()
	require.NoError(t, err)
	otherPool, err := otherSlave.Conn()
	require.NoError(t, err)
	if replicaPool != otherPool {
		_ = replicaPool.Close()
		_ = otherPool.Close()
		t.Fatalf("replica pool was recreated: %p and %p", replicaPool, otherPool)
	}
	require.True(t, masterPool != replicaPool)

	built := master.Table("test_table").UseMaster("")
	master.Close()
	slave.Close()
	_, err = master.Exec("SELECT 1")
	require.ErrorIs(t, err, sqlm.ErrConnectionClosed)
	_, err = built.Query()
	require.ErrorIs(t, err, sqlm.ErrConnectionClosed)
	require.NoError(t, sibling.Ping())
	require.NoError(t, otherSlave.Ping())

	require.NoError(t, drv.Close())
	require.Error(t, masterPool.Ping())
	require.Error(t, replicaPool.Ping())
	_, err = drv.Connect(ctx)
	require.ErrorIs(t, err, sqlm.ErrConnectionClosed)
}

func TestPoolSQLiteMemorySurvivesLifetime(t *testing.T) {
	for _, dsn := range []string{":memory:", "file::memory:", "file:pool-test?mode=memory"} {
		t.Run(dsn, func(t *testing.T) {
			drv, _ := registerPoolTest(t, dsn)
			handle, err := drv.Connect(context.Background())
			require.NoError(t, err)
			pool, err := handle.Conn()
			require.NoError(t, err)
			_, err = pool.Exec("CREATE TABLE pool_test (id INTEGER)")
			require.NoError(t, err)
			require.Equal(t, 1, pool.Stats().MaxOpenConnections)
			time.Sleep(5 * time.Millisecond)
			var count int
			require.NoError(t, pool.QueryRow("SELECT COUNT(*) FROM pool_test").Scan(&count))
		})
	}
}

func TestPoolConnectCanRetryAfterCancellation(t *testing.T) {
	drv, _ := registerPoolTest(t, filepath.Join(t.TempDir(), "retry.db"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := drv.Connect(ctx)
	require.ErrorIs(t, err, context.Canceled)
	handle, err := drv.Connect(context.Background())
	require.NoError(t, err)
	require.NoError(t, handle.Ping())
}

func TestPoolRetriesAfterStartupFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-yet-created")
	drv, _ := registerPoolTest(t, filepath.Join(dir, "retry.db"))
	ctx := context.Background()
	_, err := drv.Connect(ctx)
	require.Error(t, err)
	require.NoError(t, os.Mkdir(dir, 0o700))
	handle, err := drv.Connect(ctx)
	require.NoError(t, err)
	require.NoError(t, handle.Ping())
}

type pingCounter struct{ calls atomic.Int32 }

func (p *pingCounter) Connect(context.Context) (driver.Conn, error) {
	return &countedConn{pings: &p.calls}, nil
}
func (*pingCounter) Driver() driver.Driver { return nil }

type countedConn struct {
	driver.Conn
	pings *atomic.Int32
}

func (*countedConn) Close() error              { return nil }
func (*countedConn) Begin() (driver.Tx, error) { return countedTx{}, nil }
func (c *countedConn) Ping(context.Context) error {
	c.pings.Add(1)
	return nil
}

type countedTx struct{}

func (countedTx) Commit() error   { return nil }
func (countedTx) Rollback() error { return nil }

func TestPoolActionDoesNotPing(t *testing.T) {
	counter := &pingCounter{}
	raw := sql.OpenDB(counter)
	drv, name := registerPoolTest(t, ":memory:")
	external, err := drv.NewConn(raw, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = external.Close() })
	name += "_external"
	require.True(t, sqlm.New(&sqlm.Options{Name: name}, external))
	db := sqlm.NewInstance(context.Background(), name)
	require.NoError(t, db.Err())
	n, err := db.Action(func(sqlm.ITable, ...any) (int64, error) { return 1, nil })
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Zero(t, counter.calls.Load(), "BeginTx should not be preceded by a Ping")
	require.NoError(t, db.Ping())
	require.EqualValues(t, 1, counter.calls.Load())
}

// This smoke test is opt-in and only runs read-only queries against localhost.
func TestPoolMySQLIntegration(t *testing.T) {
	port := os.Getenv("SQLM_TEST_MYSQL_PORT")
	if port == "" {
		t.Skip("set SQLM_TEST_MYSQL_PORT to use a local test server")
	}
	portNumber, err := strconv.Atoi(port)
	require.NoError(t, err)
	require.True(t, portNumber > 0 && portNumber <= 65535)
	user := os.Getenv("SQLM_TEST_MYSQL_USER")
	if user == "" {
		user = "root"
	}
	conf := sqlm.Server{
		Protocol: "mysql", Host: "127.0.0.1", Port: portNumber, Username: user,
		Password: os.Getenv("SQLM_TEST_MYSQL_PASSWORD"), Database: "information_schema",
		Charset: "utf8mb4", MaxOpenConns: 4, MaxIdleConns: 2,
	}
	opts, err := sqlm.NewOptionsWithServer(conf)
	require.NoError(t, err)
	drv, err := store.NewDriver(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = drv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	primary, err := drv.Connect(ctx)
	require.NoError(t, err)
	replicaConf := conf
	replicaConf.Database = "performance_schema"
	switcher := drv.(sqlm.ServerSwitcher)
	replica, err := switcher.NewServerConn(ctx, &replicaConf)
	require.NoError(t, err)
	another, err := switcher.NewServerConn(ctx, &replicaConf)
	require.NoError(t, err)
	primaryPool, err := primary.Conn()
	require.NoError(t, err)
	replicaPool, err := replica.Conn()
	require.NoError(t, err)
	anotherPool, err := another.Conn()
	require.NoError(t, err)
	require.True(t, primaryPool != replicaPool)
	require.True(t, replicaPool == anotherPool)
	var database string
	require.NoError(t, replicaPool.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database))
	require.Equal(t, replicaConf.Database, database)
	require.NoError(t, replica.Close())
	require.NoError(t, another.Ping())
	require.NoError(t, drv.Close())
	require.Error(t, primaryPool.Ping())
	require.Error(t, replicaPool.Ping())
}

func BenchmarkReplicaPoolReuse(b *testing.B) {
	dir := b.TempDir()
	_, name := registerPoolTest(b, filepath.Join(dir, "primary.db"), filepath.Join(dir, "replica.db"))
	ctx := context.Background()
	want, err := sqlm.SlaverOf(ctx, name).Conn()
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		got, err := sqlm.SlaverOf(ctx, name).Conn()
		if err != nil || want != got {
			b.Fatalf("replica pool changed: %v", err)
		}
	}
}
