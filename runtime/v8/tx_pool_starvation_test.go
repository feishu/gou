package v8

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yaoapp/gou/process"
	"github.com/yaoapp/gou/query"
	"github.com/yaoapp/gou/query/gou"
	"github.com/yaoapp/xun/capsule"
	"github.com/yaoapp/xun/dbal/schema"
)

// TestTransactionNestedProcessScriptNoPoolStarvation 验证在 MaxSize=1 的极小 Runner 池下，
// 外层脚本持物理事务同步调用 Process('scripts.*') 时不会池饥饿死锁，且与外层共享同一物理 *sqlx.Tx。
func TestTransactionNestedProcessScriptNoPoolStarvation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tx_pool_starvation.db")
	mgr, err := capsule.Add("primary", "sqlite3", dbPath)
	require.NoError(t, err)
	mgr.SetAsGlobal()
	defer mgr.Close()

	sch := capsule.Schema()
	sch.MustDropTableIfExists("tx_pool_items")
	sch.MustCreateTable("tx_pool_items", func(table schema.Blueprint) {
		table.ID("id")
		table.String("tag", 64)
	})

	query.Register("default", &gou.Query{
		Query:        capsule.Query(),
		GetTableName: func(s string) string { return s },
	})
	defer query.Unregister("default")

	option := runtimeOption
	option.Mode = "performance"
	option.MinSize = 1
	option.MaxSize = 1
	option.DefaultTimeout = 120
	option.ContextTimeout = 5000

	prepareSetup(t, option)
	defer cleanupDispatcherForTest(t)

	childScript, err := MakeScript([]byte(`
		function InsertChild(tag) {
			const q = new Query("default");
			q.Run({ sql: { stmt: "INSERT INTO tx_pool_items (tag) VALUES (?)", args: [tag] } });
			return "child:" + tag;
		}
	`), "tx_child_helper.js", 0)
	require.NoError(t, err)
	childScript.ID = "tx_child_helper"
	Scripts["tx_child_helper"] = childScript
	defer delete(Scripts, "tx_child_helper")

	parentScript, err := MakeScript([]byte(`
		function RunParent(shouldFail) {
			const q = new Query("default");
			return q.Transaction(() => {
				q.Run({ sql: { stmt: "INSERT INTO tx_pool_items (tag) VALUES (?)", args: ["parent_row"] } });
				const childRes = Process("scripts.tx_child_helper.InsertChild", "child_row");
				if (shouldFail) {
					throw new Error("parent_rollback_after_child");
				}
				return childRes;
			});
		}
	`), "tx_parent_helper.js", 0)
	require.NoError(t, err)
	parentScript.ID = "tx_parent_helper"
	Scripts["tx_parent_helper"] = parentScript
	defer delete(Scripts, "tx_parent_helper")

	// 1. 外层占满 MaxSize=1 池并调用子脚本 -> 溢出 Runner 接管，且外层报错时连同子脚本写入一起物理回滚！
	procRollback, err := process.Of("scripts.tx_parent_helper.RunParent", true)
	require.NoError(t, err)
	rbRes, execErr := procRollback.Exec()
	if execErr == nil {
		if errVal, ok := rbRes.(error); ok {
			execErr = errVal
		}
	}
	require.Error(t, execErr)
	assert.Contains(t, execErr.Error(), "parent_rollback_after_child")

	cntAfterRollback, err := capsule.Query().Table("tx_pool_items").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 0, cntAfterRollback, "子脚本在溢出 Runner 内执行的写入必须与外层共享同一物理事务并一起回滚")

	// 2. 成功提交 -> 外层与子脚本写入同时落库，零死锁
	procCommit, err := process.Of("scripts.tx_parent_helper.RunParent", false)
	require.NoError(t, err)
	res, execErr := procCommit.Exec()
	require.NoError(t, execErr)
	assert.Equal(t, "child:child_row", res)

	cntAfterCommit, err := capsule.Query().Table("tx_pool_items").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 2, cntAfterCommit)
}
