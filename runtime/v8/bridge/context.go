package bridge

import (
	"context"
	"sync"

	"rogchap.com/v8go"
)

var goContextBindings sync.Map

// BindGoContext 在一次脚本或事务回调调用期间把 Go context 压栈绑定到当前 v8go Context，
// 退出时精准恢复绑定前的外层 context（支持任意层级嵌套，不破坏外层 txCtx 或请求根 context）。
func BindGoContext(ctx *v8go.Context, goctx context.Context) func() {
	if ctx == nil || goctx == nil {
		return func() {}
	}
	prev, hasPrev := goContextBindings.Load(ctx)
	goContextBindings.Store(ctx, goctx)
	var once sync.Once
	return func() {
		once.Do(func() {
			if hasPrev && prev != nil {
				goContextBindings.Store(ctx, prev)
			} else {
				goContextBindings.Delete(ctx)
			}
		})
	}
}

// GoContext 返回当前 v8go Context 已绑定的 Go context。
func GoContext(ctx *v8go.Context) context.Context {
	if ctx == nil {
		return nil
	}
	goctx, ok := goContextBindings.Load(ctx)
	if !ok {
		return nil
	}
	ctxValue, ok := goctx.(context.Context)
	if !ok {
		return nil
	}
	return ctxValue
}
