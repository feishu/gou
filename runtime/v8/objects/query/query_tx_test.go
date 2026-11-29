package query

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yaoapp/gou/model"
	"github.com/yaoapp/gou/query"
	"github.com/yaoapp/gou/query/gou"
	"github.com/yaoapp/gou/runtime/v8/bridge"
	v8process "github.com/yaoapp/gou/runtime/v8/functions/process"
	"github.com/yaoapp/xun/capsule"
	"github.com/yaoapp/xun/dbal/schema"
	"rogchap.com/v8go"
)

func setupV8TxTestEnv(t *testing.T) (func(), *v8go.Isolate, *v8go.Context, *capsule.Manager) {
	t.Helper()

	defaultDB := filepath.Join(t.TempDir(), "v8_tx_default.db")
	externalDB := filepath.Join(t.TempDir(), "v8_tx_external.db")

	mainMgr, err := capsule.Add("primary", "sqlite3", defaultDB)
	require.NoError(t, err)
	mainMgr.SetAsGlobal()

	extMgr, err := capsule.Add("external_his", "sqlite3", externalDB)
	require.NoError(t, err)

	sch := capsule.Schema()
	sch.MustDropTableIfExists("v8_tx_users")
	sch.MustCreateTable("v8_tx_users", func(table schema.Blueprint) {
		table.ID("id")
		table.String("code", 64).Unique()
		table.String("name", 64)
	})

	_, err = extMgr.Query().DB(true).Exec(`CREATE TABLE IF NOT EXISTS ext_logs (id INTEGER PRIMARY KEY AUTOINCREMENT, msg TEXT)`)
	require.NoError(t, err)

	// 注册 default 与 external_his 两套 Query 引擎
	query.Register("default", &gou.Query{
		Query:        capsule.Query(),
		GetTableName: func(s string) string { return s },
	})
	query.Register("external_his", &gou.Query{
		Query:        extMgr.Query(),
		GetTableName: func(s string) string { return s },
	})

	// 加载测试模型以验证 Process('models.*') 与 new Query() 同事务原子性
	modDSL := []byte(`{
		"name": "v8_tx_user",
		"table": { "name": "v8_tx_users" },
		"columns": [
			{ "name": "id", "type": "ID" },
			{ "name": "code", "type": "string", "unique": true },
			{ "name": "name", "type": "string" }
		]
	}`)
	_, err = model.LoadSource(modDSL, "v8_tx_user", "v8_tx_user.mod.yao")
	require.NoError(t, err)

	iso := v8go.NewIsolate()
	global := v8go.NewObjectTemplate(iso)
	global.Set("Query", New().ExportFunction(iso))
	global.Set("Process", v8process.ExportFunction(iso))
	ctx := v8go.NewContext(iso, global)

	cleanup := func() {
		ctx.Close()
		iso.Dispose()
		delete(model.Models, "v8_tx_user")
		query.Unregister("default")
		query.Unregister("external_his")
		_ = extMgr.Close()
		_ = mainMgr.Close()
	}
	return cleanup, iso, ctx, extMgr
}

func TestV8QueryTransactionEndToEnd(t *testing.T) {
	cleanup, _, ctx, extMgr := setupV8TxTestEnv(t)
	defer cleanup()

	// 1. 混合 Process('models.v8_tx_user.create/upsert') + new Query().Run/Paginate 同事务提交与返回值透传
	val, err := ctx.RunScript(`
		(function () {
			const q = new Query("default");
			return q.Transaction(() => {
				const id1 = Process("models.v8_tx_user.create", { code: "U1", name: "Alice" });
				q.Run({ sql: { stmt: "INSERT INTO v8_tx_users (code, name) VALUES (?, ?)", args: ["U2", "Bob"] } });
				Process("models.v8_tx_user.upsert", { code: "U1", name: "Alice-Upserted" }, "code", ["name"]);
				const page = q.Paginate({
					select: ["code", "name"],
					from: "v8_tx_users",
					orders: [{ column: "code", option: "asc" }],
					page: 1,
					pagesize: 10
				});
				return { id1, total: page.total, count: page.items.length };
			});
		})();
	`, "tx_commit.js")
	require.NoError(t, err)
	goVal, err := bridge.GoValue(val, ctx)
	require.NoError(t, err)
	resMap, ok := goVal.(map[string]interface{})
	require.True(t, ok)
	assert.EqualValues(t, 2, resMap["total"])
	assert.EqualValues(t, 2, resMap["count"])

	rowU1, err := capsule.Query().Table("v8_tx_users").Where("code", "U1").First()
	require.NoError(t, err)
	assert.Equal(t, "Alice-Upserted", rowU1["name"], "upsert 必须在事务内生效")

	// 2. 事务内混合 models.create + models.upsert + query.Run 抛错 -> 全部原子回滚
	_, err = ctx.RunScript(`
		(function () {
			const q = new Query("default");
			q.Transaction(() => {
				Process("models.v8_tx_user.create", { code: "RB1", name: "RollbackModel" });
				q.Run({ sql: { stmt: "INSERT INTO v8_tx_users (code, name) VALUES (?, ?)", args: ["RB2", "RollbackSQL"] } });
				Process("models.v8_tx_user.upsert", { code: "U2", name: "ShouldNotPersist" }, "code", ["name"]);
				throw new Error("force rollback");
			});
		})();
	`, "tx_rollback.js")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "force rollback")

	cntRB, err := capsule.Query().Table("v8_tx_users").WhereIn("code", []interface{}{"RB1", "RB2"}).Count()
	require.NoError(t, err)
	assert.EqualValues(t, 0, cntRB, "models.create 与 query.Run 写入必须同时回滚")

	rowU2, err := capsule.Query().Table("v8_tx_users").Where("code", "U2").First()
	require.NoError(t, err)
	assert.Equal(t, "Bob", rowU2["name"], "upsert 修改也必须随事务一起回滚")

	// 3. 嵌套 SAVEPOINT + BindGoContext 栈式恢复：内层抛错被外层 catch 后，外层后续写入仍留在同一事务中
	valNested, err := ctx.RunScript(`
		(function () {
			const q = new Query("default");
			return q.Transaction(() => {
				q.Run({ sql: { stmt: "INSERT INTO v8_tx_users (code, name) VALUES (?, ?)", args: ["N_OUTER_1", "Outer1"] } });
				let caught = "";
				try {
					q.Transaction(() => {
						Process("models.v8_tx_user.create", { code: "N_INNER_FAIL", name: "InnerFail" });
						throw new Error("inner savepoint error");
					});
				} catch (e) {
					caught = String(e.message || e);
				}
				// 如果 BindGoContext 未做栈恢复，此处将逃逸出事务；再加一层成功嵌套验证
				q.Transaction(() => {
					q.Run({ sql: { stmt: "INSERT INTO v8_tx_users (code, name) VALUES (?, ?)", args: ["N_INNER_OK", "InnerOk"] } });
				});
				Process("models.v8_tx_user.create", { code: "N_OUTER_2", name: "Outer2" });
				return caught;
			});
		})();
	`, "tx_nested.js")
	require.NoError(t, err)
	assert.Contains(t, valNested.String(), "inner savepoint error")

	hasInnerFail, _ := capsule.Query().Table("v8_tx_users").Where("code", "N_INNER_FAIL").Exists()
	hasOuter1, _ := capsule.Query().Table("v8_tx_users").Where("code", "N_OUTER_1").Exists()
	hasInnerOk, _ := capsule.Query().Table("v8_tx_users").Where("code", "N_INNER_OK").Exists()
	hasOuter2, _ := capsule.Query().Table("v8_tx_users").Where("code", "N_OUTER_2").Exists()
	assert.False(t, hasInnerFail, "内层失败必须由 SAVEPOINT 精确回滚")
	assert.True(t, hasOuter1 && hasInnerOk && hasOuter2, "外层和成功内层必须完整提交")

	// 4. 活跃物理事务内禁止裸 SQL COMMIT / START TRANSACTION
	_, err = ctx.RunScript(`
		(function () {
			const q = new Query("default");
			q.Transaction(() => {
				q.Run({ sql: { stmt: "INSERT INTO v8_tx_users (code, name) VALUES (?, ?)", args: ["RAW_TX_BLOCKED", "Blocked"] } });
				q.Run({ sql: { stmt: "COMMIT;" } });
			});
		})();
	`, "tx_raw_blocked.js")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "禁止在物理事务内执行裸 SQL 事务控制语句")
	hasBlocked, _ := capsule.Query().Table("v8_tx_users").Where("code", "RAW_TX_BLOCKED").Exists()
	assert.False(t, hasBlocked)

	// 5. 多数据源隔离：default 回滚不影响外部 external_his 数据源（不会错绑 default 的 tx）
	unbindParent := bridge.BindGoContext(ctx, context.Background())
	defer unbindParent()

	_, err = ctx.RunScript(`
		(function () {
			const qDefault = new Query("default");
			const qExt = new Query("external_his");
			qDefault.Transaction(() => {
				qDefault.Run({ sql: { stmt: "INSERT INTO v8_tx_users (code, name) VALUES (?, ?)", args: ["ISO_DEFAULT_RB", "DefaultRB"] } });
				qExt.Run({ sql: { stmt: "INSERT INTO ext_logs (msg) VALUES (?)", args: ["ext_independent"] } });
				throw new Error("rollback default only");
			});
		})();
	`, "tx_multi_ds.js")
	require.Error(t, err)

	hasDefaultRB, _ := capsule.Query().Table("v8_tx_users").Where("code", "ISO_DEFAULT_RB").Exists()
	assert.False(t, hasDefaultRB, "default 主库写入应回滚")

	hasExtLog, err := extMgr.Query().Table("ext_logs").Where("msg", "ext_independent").Exists()
	require.NoError(t, err)
	assert.True(t, hasExtLog, "外部数据源不得误绑 default 事务，应独立提交")
}
