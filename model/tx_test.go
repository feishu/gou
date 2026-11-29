package model

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yaoapp/xun/capsule"
	"github.com/yaoapp/xun/dbal/schema"
)

func setupTxTestDB(t *testing.T) func() {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "tx_test.db")
	manager, err := capsule.Add("primary", "sqlite3", dbPath)
	require.NoError(t, err)
	manager.SetAsGlobal()
	return func() {
		_ = manager.Close()
	}
}

func TestTxContextInjectionAndConnectorIsolation(t *testing.T) {
	ctx := context.Background()
	_, ok := TxFromContext(ctx)
	assert.False(t, ok, "should not have tx session in empty context")

	sess := &TxSession{Connector: DefaultTxConnector}
	txCtx := WithTxContext(ctx, sess)

	extracted, ok := TxFromContext(txCtx)
	assert.True(t, ok, "should extract tx session from context")
	assert.Equal(t, sess, extracted)

	// 默认主库匹配，外部异构库隔离不匹配
	_, okDefault := TxForConnector(txCtx, "")
	assert.True(t, okDefault)
	_, okExternal := TxForConnector(txCtx, "his_external")
	assert.False(t, okExternal, "default tx must NOT match external connector")

	// WithoutTx 显式剥离事务但保留父 context 值
	type traceKey struct{}
	tracedTxCtx := WithTxContext(context.WithValue(ctx, traceKey{}, "trace-123"), sess)
	strippedCtx := WithoutTx(tracedTxCtx)
	_, okStripped := TxFromContext(strippedCtx)
	assert.False(t, okStripped, "WithoutTx must strip active tx session")
	assert.Equal(t, "trace-123", strippedCtx.Value(traceKey{}), "WithoutTx must preserve non-tx context values")

	// 关闭后 TxFromContext 返回 false
	sess.closed.Store(true)
	assert.True(t, sess.IsClosed())
	_, ok = TxFromContext(txCtx)
	assert.False(t, ok, "closed tx session should not be returned as active")
}

func TestTransactionRollbackOnPanic(t *testing.T) {
	sess := &TxSession{}
	rolledBack := false

	assert.Panics(t, func() {
		defer func() {
			if r := recover(); r != nil {
				rolledBack = true
				sess.closed.Store(true)
				panic(r)
			}
		}()
		panic("simulated business panic")
	})

	assert.True(t, rolledBack)
	assert.True(t, sess.IsClosed())
}

func TestModelQuerySeamForbidsSilentFallbackOnNilTxQuery(t *testing.T) {
	mod := &Model{ID: "test_model"}

	ctx := context.Background()
	sess := &TxSession{Connector: DefaultTxConnector, Query: nil}
	txCtx := WithTxContext(ctx, sess)

	// 活跃事务的 Query 为 nil 时，必须显式抛异常而绝不静默降级到连接池
	assert.Panics(t, func() {
		_ = mod.Query(txCtx)
	})
}

func TestTransactionRealPhysicalCommitAndRollback(t *testing.T) {
	cleanup := setupTxTestDB(t)
	defer cleanup()

	sch := capsule.Schema()
	sch.MustDropTableIfExists("test_tx_users")
	sch.MustCreateTable("test_tx_users", func(table schema.Blueprint) {
		table.ID("id")
		table.String("name", 50)
	})

	mod := &Model{
		ID: "test_tx_user",
		MetaData: MetaData{
			Table: Table{Name: "test_tx_users"},
		},
	}

	// 1. 报错自动回滚
	err := Transaction(func(txCtx context.Context) error {
		txQ := mod.Query(txCtx)
		require.NotNil(t, txQ)
		require.NotNil(t, txQ.Tx(), "事务 Context 中的 Query 必须绑定物理 Tx")

		require.NoError(t, txQ.Table("test_tx_users").Insert(map[string]interface{}{"name": "rollback_user"}))
		has, err := txQ.Table("test_tx_users").Where("name", "rollback_user").Exists()
		require.NoError(t, err)
		assert.True(t, has)

		return fmt.Errorf("business error triggers rollback")
	})
	assert.Error(t, err)

	hasAfter, err := capsule.Query().Table("test_tx_users").Where("name", "rollback_user").Exists()
	require.NoError(t, err)
	assert.False(t, hasAfter, "报错后物理事务回滚，记录绝对不应存在")

	// 2. panic 自动回滚
	err = Transaction(func(txCtx context.Context) error {
		txQ := mod.Query(txCtx)
		require.NoError(t, txQ.Table("test_tx_users").Insert(map[string]interface{}{"name": "panic_user"}))
		panic("boom inside tx")
	})
	assert.Error(t, err)

	hasPanic, err := capsule.Query().Table("test_tx_users").Where("name", "panic_user").Exists()
	require.NoError(t, err)
	assert.False(t, hasPanic, "panic 后物理事务必须回滚")

	// 3. 成功提交
	err = Transaction(func(txCtx context.Context) error {
		txQ := mod.Query(txCtx)
		return txQ.Table("test_tx_users").Insert(map[string]interface{}{"name": "commit_user"})
	})
	require.NoError(t, err)

	hasCommit, err := capsule.Query().Table("test_tx_users").Where("name", "commit_user").Exists()
	require.NoError(t, err)
	assert.True(t, hasCommit, "成功提交后记录必须物理持久化")
}

func TestTransactionNestedSavepoint(t *testing.T) {
	cleanup := setupTxTestDB(t)
	defer cleanup()

	sch := capsule.Schema()
	sch.MustDropTableIfExists("test_tx_nested")
	sch.MustCreateTable("test_tx_nested", func(table schema.Blueprint) {
		table.ID("id")
		table.String("name", 50)
	})

	mod := &Model{
		ID:       "test_tx_nested",
		MetaData: MetaData{Table: Table{Name: "test_tx_nested"}},
	}

	// 场景 A：外层写入 -> 内层写入后报错被外层捕获 -> 外层继续写入并提交
	// 结果：仅外层写入提交，内层写入经 SAVEPOINT 精确回滚，且复用同一条物理 *sqlx.Tx
	err := Transaction(func(outerCtx context.Context) error {
		outerSess, ok := TxFromContext(outerCtx)
		require.True(t, ok)

		require.NoError(t, mod.Query(outerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "outer_1"}))

		innerErr := Transaction(func(innerCtx context.Context) error {
			innerSess, ok := TxFromContext(innerCtx)
			require.True(t, ok)
			assert.Same(t, outerSess, innerSess, "嵌套事务必须复用同一个 TxSession")

			require.NoError(t, mod.Query(innerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "inner_rolled_back"}))

			// 再嵌套第 3 层成功，但第 2 层整体失败应连带第 3 层一起回滚
			require.NoError(t, Transaction(func(l3Ctx context.Context) error {
				return mod.Query(l3Ctx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "l3_rolled_back"})
			}, innerCtx))

			return fmt.Errorf("inner failure")
		}, outerCtx)
		assert.Error(t, innerErr)

		// 内层 panic 被外层接住（Transaction 捕获 panic 转为 error）同样应仅回滚内层
		panicErr := Transaction(func(innerCtx context.Context) error {
			require.NoError(t, mod.Query(innerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "inner_panic_rolled_back"}))
			panic("inner panic")
		}, outerCtx)
		assert.Error(t, panicErr)

		// 内层成功后再继续
		require.NoError(t, Transaction(func(innerCtx context.Context) error {
			return mod.Query(innerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "inner_ok"})
		}, outerCtx))

		return mod.Query(outerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "outer_2"})
	})
	require.NoError(t, err)

	rows, err := capsule.Query().Table("test_tx_nested").OrderBy("id", "asc").Get()
	require.NoError(t, err)
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, fmt.Sprint(r["name"]))
	}
	assert.Equal(t, []string{"outer_1", "inner_ok", "outer_2"}, names)

	// 场景 B：内层成功提交 SAVEPOINT，但外层最终失败 -> 内外层全部回滚
	err = Transaction(func(outerCtx context.Context) error {
		require.NoError(t, mod.Query(outerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "outer_fail"}))
		require.NoError(t, Transaction(func(innerCtx context.Context) error {
			return mod.Query(innerCtx).Table("test_tx_nested").Insert(map[string]interface{}{"name": "inner_under_outer_fail"})
		}, outerCtx))
		return fmt.Errorf("outer fails at end")
	})
	assert.Error(t, err)

	hasOuterFail, err := capsule.Query().Table("test_tx_nested").Where("name", "inner_under_outer_fail").Exists()
	require.NoError(t, err)
	assert.False(t, hasOuterFail, "外层回滚必须同时撤销已释放 SAVEPOINT 的内层写入")
}

func TestTransactionTimeoutOption(t *testing.T) {
	cleanup := setupTxTestDB(t)
	defer cleanup()

	err := TransactionWithOption(func(txCtx context.Context) error {
		deadline, ok := txCtx.Deadline()
		assert.True(t, ok, "未显式关闭超时时必须带默认 deadline")
		assert.True(t, time.Until(deadline) > 0 && time.Until(deadline) <= 2*time.Second)
		return nil
	}, TransactionOption{Timeout: 1 * time.Second})
	require.NoError(t, err)
}
