package query

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/yaoapp/gou/crypto"
	"github.com/yaoapp/gou/model"
	"github.com/yaoapp/gou/query"
	"github.com/yaoapp/gou/query/share"
	"github.com/yaoapp/gou/runtime/v8/bridge"
	"github.com/yaoapp/kun/any"
	"github.com/yaoapp/kun/exception"
	"github.com/yaoapp/kun/log"
	"github.com/yaoapp/kun/maps"
	"rogchap.com/v8go"
)

// Object Javascript API
type Object struct{}

// New create a new Query Object
func New() *Object {
	return &Object{}
}

// ExportObject Export as a Query Object
// var query = new Query("engine")
// query.Get({"select":["id"], "from":"user", "limit":1})
// query.Paginate({"select":["id"], "from":"user"})
// query.First({"select":["id"], "from":"user"})
// query.Run({"stmt":"show version"})
// query.Transaction(function() { ... }, { timeout: 10000 })
func (obj *Object) ExportObject(iso *v8go.Isolate) *v8go.ObjectTemplate {
	tmpl := v8go.NewObjectTemplate(iso)
	tmpl.Set("Get", obj.get(iso))
	tmpl.Set("Run", obj.run(iso))
	tmpl.Set("Paginate", obj.paginate(iso))
	tmpl.Set("First", obj.first(iso))
	tmpl.Set("Transaction", obj.transaction(iso))
	return tmpl
}

// ExportFunction Export as a javascript Query constructor
// var query = new Query("engine")
func (obj *Object) ExportFunction(iso *v8go.Isolate) *v8go.FunctionTemplate {
	object := obj.ExportObject(iso)
	tmpl := v8go.NewFunctionTemplate(iso, func(info *v8go.FunctionCallbackInfo) *v8go.Value {

		var name = "default"
		args := info.Args()
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			if trimmed := strings.TrimSpace(args[0].String()); trimmed != "" {
				name = trimmed
			}
		}

		if _, err := query.Select(name); err != nil {
			msg := fmt.Sprintf("Query Engine %s does not loaded", name)
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		this, err := object.NewInstance(info.Context())
		if err != nil {
			msg := fmt.Sprintf("Query Engine: %s", err.Error())
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		this.Set("name", name)
		return this.Value
	})
	return tmpl
}

func (obj *Object) get(iso *v8go.Isolate) *v8go.FunctionTemplate {
	return v8go.NewFunctionTemplate(iso, func(info *v8go.FunctionCallbackInfo) *v8go.Value {
		args := info.Args()
		if len(args) < 1 {
			msg := fmt.Sprintf("Query: %s", "Missing parameters")
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		data, err := obj.runQueryGet(iso, info, args[0])
		if err != nil {
			msg := fmt.Sprintf("Query: %s", err.Error())
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		return obj.response(iso, info, data)
	})
}

func (obj *Object) first(iso *v8go.Isolate) *v8go.FunctionTemplate {
	return v8go.NewFunctionTemplate(iso, func(info *v8go.FunctionCallbackInfo) *v8go.Value {
		args := info.Args()
		if len(args) < 1 {
			msg := fmt.Sprintf("Query: %s", "Missing parameters")
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		data, err := obj.runQueryFirst(iso, info, args[0])
		if err != nil {
			msg := fmt.Sprintf("Query: %s", err.Error())
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		return obj.response(iso, info, data)
	})
}

func (obj *Object) paginate(iso *v8go.Isolate) *v8go.FunctionTemplate {
	return v8go.NewFunctionTemplate(iso, func(info *v8go.FunctionCallbackInfo) *v8go.Value {
		args := info.Args()
		if len(args) < 1 {
			msg := fmt.Sprintf("Query: %s", "Missing parameters")
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		data, err := obj.runQueryPaginate(iso, info, args[0])
		if err != nil {
			msg := fmt.Sprintf("Query: %s", err.Error())
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		return obj.response(iso, info, data)
	})
}

func (obj *Object) run(iso *v8go.Isolate) *v8go.FunctionTemplate {
	return v8go.NewFunctionTemplate(iso, func(info *v8go.FunctionCallbackInfo) *v8go.Value {
		args := info.Args()
		if len(args) < 1 {
			msg := fmt.Sprintf("Query: %s", "Missing parameters")
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		data, err := obj.runQueryRun(iso, info, args[0])
		if err != nil {
			msg := fmt.Sprintf("Query: %s", err.Error())
			log.Error("%s", msg)
			return bridge.JsException(info.Context(), msg)
		}

		return obj.response(iso, info, data)
	})
}

// transaction 在当前 Query 绑定的数据源上执行物理数据库事务（支持同连接 SAVEPOINT 嵌套）
// 用法：query.Transaction(fn, { timeout?: number })
func (obj *Object) transaction(iso *v8go.Isolate) *v8go.FunctionTemplate {
	return v8go.NewFunctionTemplate(iso, func(info *v8go.FunctionCallbackInfo) *v8go.Value {
		args := info.Args()
		if len(args) < 1 || !args[0].IsFunction() {
			return bridge.JsException(info.Context(), "Query.Transaction: first argument must be a function")
		}

		fn, err := args[0].AsFunction()
		if err != nil {
			return bridge.JsException(info.Context(), fmt.Sprintf("Query.Transaction: %s", err.Error()))
		}

		engineName, engine, err := obj.getEngineWithName(info)
		if err != nil {
			return bridge.JsException(info.Context(), fmt.Sprintf("Query.Transaction: %s", err.Error()))
		}

		opt := model.TransactionOption{
			Connector: engineName,
		}
		if binder, ok := engine.(share.QueryBinder); ok {
			opt.Query = binder.BaseQuery()
		}

		// 可选参数：{ timeout?: number }（单位毫秒；<0 表示不额外附加默认超时）
		if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
			optVal, optErr := bridge.GoValue(args[1], info.Context())
			if optErr != nil {
				return bridge.JsException(info.Context(), fmt.Sprintf("Query.Transaction: invalid options: %s", optErr.Error()))
			}
			if optMap, ok := optVal.(map[string]interface{}); ok {
				if rawTimeout, exists := optMap["timeout"]; exists && rawTimeout != nil {
					timeoutMs := any.Of(rawTimeout).CInt()
					if timeoutMs < 0 {
						opt.Timeout = -1
					} else if timeoutMs > 0 {
						opt.Timeout = time.Duration(timeoutMs) * time.Millisecond
					}
				}
			}
		}

		parentCtx := bridge.GoContext(info.Context())
		if parentCtx == nil {
			parentCtx = context.Background()
		}

		var resultVal *v8go.Value
		txErr := model.TransactionWithOption(func(txCtx context.Context) error {
			unbind := bridge.BindGoContext(info.Context(), txCtx)
			defer unbind()

			val, callErr := fn.Call(info.This())
			if callErr != nil {
				return callErr
			}
			resultVal = val
			return nil
		}, opt, parentCtx)

		if txErr != nil {
			return bridge.JsException(info.Context(), txErr.Error())
		}
		if resultVal == nil {
			return v8go.Undefined(iso)
		}
		return resultVal
	})
}

func (obj *Object) runQueryGet(iso *v8go.Isolate, info *v8go.FunctionCallbackInfo, param *v8go.Value) (data interface{}, err error) {
	defer func() { err = exception.Catch(recover()) }()
	dsl, input, err := obj.getQueryDSL(info, param)
	if err != nil {
		msg := fmt.Sprintf("Query: %s", err.Error())
		log.Error("%s", msg)
		return nil, err
	}
	data = dsl.Get(input)
	if crypto.IsEngineCryptoEnabled() {
		data = crypto.SniffAndDecrypt(data)
	}
	return obj.response(iso, info, data), err
}

func (obj *Object) runQueryPaginate(iso *v8go.Isolate, info *v8go.FunctionCallbackInfo, param *v8go.Value) (data interface{}, err error) {
	defer func() { err = exception.Catch(recover()) }()
	dsl, input, err := obj.getQueryDSL(info, param)
	if err != nil {
		msg := fmt.Sprintf("Query: %s", err.Error())
		log.Error("%s", msg)
		return nil, err
	}
	data = dsl.Paginate(input)
	if crypto.IsEngineCryptoEnabled() {
		data = crypto.SniffAndDecrypt(data)
	}
	return obj.response(iso, info, data), err
}

func (obj *Object) runQueryFirst(iso *v8go.Isolate, info *v8go.FunctionCallbackInfo, param *v8go.Value) (data interface{}, err error) {
	defer func() { err = exception.Catch(recover()) }()
	dsl, input, err := obj.getQueryDSL(info, param)
	if err != nil {
		msg := fmt.Sprintf("Query: %s", err.Error())
		log.Error("%s", msg)
		return nil, err
	}
	data = dsl.First(input)
	if crypto.IsEngineCryptoEnabled() {
		data = crypto.SniffAndDecrypt(data)
	}
	return obj.response(iso, info, data), err
}

func (obj *Object) runQueryRun(iso *v8go.Isolate, info *v8go.FunctionCallbackInfo, param *v8go.Value) (data interface{}, err error) {
	defer func() { err = exception.Catch(recover()) }()
	dsl, input, err := obj.getQueryDSL(info, param)
	if err != nil {
		msg := fmt.Sprintf("Query: %s", err.Error())
		log.Error("%s", msg)
		return nil, err
	}
	data = dsl.Run(input)
	if crypto.IsEngineCryptoEnabled() {
		data = crypto.SniffAndDecrypt(data)
	}
	return obj.response(iso, info, data), err
}

func (obj *Object) response(iso *v8go.Isolate, info *v8go.FunctionCallbackInfo, data interface{}) *v8go.Value {
	res, err := bridge.JsValue(info.Context(), data)
	if err != nil {
		msg := fmt.Sprintf("Query: %s", err.Error())
		log.Error("%s", msg)
		return bridge.JsException(info.Context(), msg)
	}
	return res
}

func (obj *Object) getEngineWithName(info *v8go.FunctionCallbackInfo) (string, share.DSL, error) {
	nameVal, err := info.This().Get("name")
	if err != nil {
		return "", nil, err
	}
	engineName := strings.TrimSpace(nameVal.String())
	if engineName == "" {
		engineName = model.DefaultTxConnector
	}
	engine, err := query.Select(engineName)
	if err != nil {
		return engineName, nil, err
	}
	return engineName, engine, nil
}

func (obj *Object) getQueryDSL(info *v8go.FunctionCallbackInfo, param *v8go.Value) (share.DSL, maps.MapStrAny, error) {

	engineName, engine, err := obj.getEngineWithName(info)
	if err != nil {
		msg := fmt.Sprintf("Query: %s", err.Error())
		log.Error("%s", msg)
		return nil, nil, err
	}

	v, err := bridge.GoValue(param, info.Context())
	if err != nil {
		return nil, nil, err
	}

	switch v.(type) {
	case map[string]interface{}:
		var params = maps.Of(v.(map[string]interface{}))
		dsl, err := engine.Load(params) // should be cached
		if err != nil {
			return nil, nil, err
		}
		// 绑定当前 V8 调用上下文；仅当数据源匹配时复用活跃物理事务，严禁污染外部异构库
		if goctx := bridge.GoContext(info.Context()); goctx != nil {
			if binder, ok := dsl.(share.QueryBinder); ok {
				if sess, hasTx := model.TxForConnector(goctx, engineName); hasTx {
					dsl = binder.BindQuery(goctx, sess.Query)
				} else {
					dsl = binder.BindQuery(goctx, nil)
				}
			}
		}
		return dsl, params, nil
	}
	return nil, nil, fmt.Errorf("Query: %s", "parameters fomart error")
}
