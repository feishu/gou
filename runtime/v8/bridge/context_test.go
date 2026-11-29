package bridge

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"rogchap.com/v8go"
)

func TestBindGoContextStackRestore(t *testing.T) {
	iso := v8go.NewIsolate()
	defer iso.Dispose()

	v8ctx := v8go.NewContext(iso)
	defer v8ctx.Close()

	type ctxKey string
	rootCtx := context.WithValue(context.Background(), ctxKey("level"), "root")
	tx1Ctx := context.WithValue(rootCtx, ctxKey("level"), "tx1")
	tx2Ctx := context.WithValue(tx1Ctx, ctxKey("level"), "tx2")

	assert.Nil(t, GoContext(v8ctx))

	unbindRoot := BindGoContext(v8ctx, rootCtx)
	assert.Equal(t, rootCtx, GoContext(v8ctx))

	unbindTx1 := BindGoContext(v8ctx, tx1Ctx)
	assert.Equal(t, tx1Ctx, GoContext(v8ctx))

	unbindTx2 := BindGoContext(v8ctx, tx2Ctx)
	assert.Equal(t, tx2Ctx, GoContext(v8ctx))

	// 内层退出恢复 tx1（且重复调用 unbindTx2 幂等无副作用）
	unbindTx2()
	unbindTx2()
	assert.Equal(t, tx1Ctx, GoContext(v8ctx))

	// 外层事务退出恢复 root
	unbindTx1()
	assert.Equal(t, rootCtx, GoContext(v8ctx))

	// 根上下文退出清空绑定
	unbindRoot()
	assert.Nil(t, GoContext(v8ctx))
}
